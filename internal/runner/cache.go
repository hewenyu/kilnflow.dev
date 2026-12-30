package runner

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"

	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
	"github.com/hewenyu/kilnflow.dev/internal/toolchain"
)

// 本地缓存的清单、容量回收和按范围清理（PLAN #8.3）。
//
// 数据目录中的每一项缓存或过程数据都是一个 cacheItem：toolcache 目录、解包的 runtime、git 镜像、CAS 对象、
// buildctl、保留的工作区，以及旧布局之前的 toolcache。镜像不在数据目录中，单独记录在 images.json。
// 清单上报给 Server（CacheReport），在 Dashboard 和 kiln runner cache 中显示；清理请求按清单中的字段筛选。

// 缓存的类别（CacheEntry.kind）。
const (
	kindToolcache = "toolcache"
	kindRuntime   = "runtime"
	kindGit       = "git"
	kindCAS       = "cas"
	kindBuildkit  = "buildkit"
	kindWork      = "work"
	kindImage     = "image"
	kindLegacy    = "legacy" // 旧布局的 toolcache（toolcache/<repo>/<平台>/<名称>），不再使用，清理时直接删除
)

const (
	// gcFileName 是数据目录中记录上一次清理结果的文件。
	gcFileName = "gc.json"
	// attemptMetaName 是工作区中记录 job 所属仓库的文件（work/<attempt>/kiln-job.json）。
	attemptMetaName = "kiln-job.json"
)

// cacheItem 是数据目录中的一项缓存。
type cacheItem struct {
	kind     string
	repoID   int64
	platform string
	domain   string
	name     string
	path     string // 绝对路径
	size     int64
	lastUsed time.Time
	// temp 表示 runtime 目录中安装过程的残留（下载到一半的发行包、解包目录），按过程数据的保留期删除。
	temp bool
	// buildkitVol 非空表示 BuildKit 持久化缓存卷对应的槽位锁文件。
	buildkitVol string
}

// installedRuntime 判断是不是装好的 runtime：它是工具，保留期和容量都与缓存分开（PLAN #12.8）。
func (it *cacheItem) installedRuntime() bool { return it.kind == kindRuntime && !it.temp }

// expiresAt 返回按保留策略到期的时间；旧布局的 toolcache 立即到期，装好的 runtime 按 toolchain.Retention。
func (it *cacheItem) expiresAt() time.Time {
	switch it.kind {
	case kindLegacy:
		return it.lastUsed // 不再使用，下次清理时删除
	case kindWork:
		return it.lastUsed.Add(workRetention)
	case kindRuntime:
		// 装好的 runtime 和安装残留的规则只在 toolchain 中定义
		return toolchain.ExpiresAt(it.name, it.lastUsed, CacheRetention)
	}
	return it.lastUsed.Add(CacheRetention)
}

// entry 返回上报用的清单项；work 相对 cfg.Dir，其余缓存相对 cfg.cacheDir()。
func (it *cacheItem) entry(cfg *Config) *runnerv1.CacheEntry {
	base := cfg.cacheDir()
	if it.kind == kindWork {
		base = cfg.Dir
	}
	rel, err := filepath.Rel(base, it.path)
	if err != nil {
		rel = it.path
	}
	return &runnerv1.CacheEntry{
		Kind: it.kind, RepoId: it.repoID, Platform: it.platform, Domain: it.domain, Name: it.name,
		Path: filepath.ToSlash(rel), SizeBytes: it.size, LastUsedAt: it.lastUsed.Unix(), ExpiresAt: it.expiresAt().Unix(),
	}
}

// scanCache 列出缓存目录与工作区中的全部缓存项（计算大小，可能较慢）。目录不存在时跳过。
func scanCache(ctx context.Context, cfg *Config) ([]*cacheItem, error) {
	var items []*cacheItem
	var errs []error
	add := func(kind, p string, f func(*cacheItem)) {
		info, err := os.Lstat(p)
		if err != nil {
			return
		}
		it := &cacheItem{kind: kind, path: p, lastUsed: info.ModTime(), name: filepath.Base(p)}
		if info.IsDir() {
			it.size = dirSize(p)
		} else {
			it.size = info.Size()
		}
		if f != nil {
			f(it)
		}
		items = append(items, it)
	}
	// toolcache/<执行身份>/<repo>/<平台>/<名称>；第一层是数字的是旧布局 toolcache/<repo>/<平台>/<名称>
	walkLevels(cfg.cachePath(toolcacheDirName), 1, func(parts []string, p string) {
		if _, err := strconv.ParseInt(parts[0], 10, 64); err == nil {
			walkLevels(p, 2, func(sub []string, q string) {
				repo, _ := strconv.ParseInt(parts[0], 10, 64)
				add(kindLegacy, q, func(it *cacheItem) { it.repoID, it.platform = repo, platformName(sub[0]) })
			})
			return
		}
		walkLevels(p, 3, func(sub []string, q string) {
			repo, err := strconv.ParseInt(sub[0], 10, 64)
			if err != nil {
				return
			}
			add(kindToolcache, q, func(it *cacheItem) { it.domain, it.repoID, it.platform = parts[0], repo, platformName(sub[1]) })
		})
	})
	walkLevels(cfg.cachePath(rtDirName), 1, func(parts []string, p string) {
		if parts[0] == toolchain.LocksDirName {
			return // 安装锁（空文件），不是缓存，也不能删（见 toolchain.LocksDirName）
		}
		add(kindRuntime, p, func(it *cacheItem) { it.temp = toolchain.IsTemp(parts[0]) })
	})
	walkLevels(cfg.cachePath(gitDirName), 1, func(parts []string, p string) {
		add(kindGit, p, func(it *cacheItem) {
			raw := strings.TrimSuffix(parts[0], ".git")
			idStr, _, _ := strings.Cut(raw, "-sub-")
			it.repoID, _ = strconv.ParseInt(idStr, 10, 64)
		})
	})
	walkLevels(cfg.cachePath(buildkitDirName), 1, func(parts []string, p string) {
		if repoID, plat, vol, ok := parseBuildkitSlotFile(parts[0]); ok {
			add(kindBuildkit, p, func(it *cacheItem) {
				it.repoID = repoID
				it.platform = plat
				it.buildkitVol = vol
			})
			return
		}
		add(kindBuildkit, p, nil)
	})
	walkLevels(cfg.path(workDirName), 1, func(_ []string, p string) {
		add(kindWork, p, func(it *cacheItem) { it.repoID = readAttemptRepo(p) })
	})
	err := (&cas.FSStore{Root: cfg.cachePath(casDirName)}).Walk(ctx, func(o cas.Object) error {
		items = append(items, &cacheItem{kind: kindCAS, path: o.Path, name: filepath.Base(o.Path), size: o.Size, lastUsed: o.ModTime})
		return nil
	})
	if err != nil {
		errs = append(errs, err)
	}
	return items, errors.Join(errs...)
}

// walkLevels 对 root 下第 depth 层的每个条目调用 fn（parts 是 root 之后的各级名称）；只进入目录，跳过符号链接。
func walkLevels(root string, depth int, fn func(parts []string, p string)) {
	var walk func(dir string, parts []string)
	walk = func(dir string, parts []string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			p := filepath.Join(dir, e.Name())
			sub := append(slices.Clone(parts), e.Name())
			if len(sub) == depth {
				fn(sub, p)
				continue
			}
			if e.IsDir() && e.Type()&fs.ModeSymlink == 0 {
				walk(p, sub)
			}
		}
	}
	walk(root, nil)
}

// platformName 把目录名（os-arch）转换回平台（os/arch）。
func platformName(dir string) string {
	return strings.Replace(dir, "-", "/", 1)
}

// attemptMeta 是 work/<attempt>/kiln-job.json 的内容。
type attemptMeta struct {
	RepoID int64 `json:"repo_id"`
	JobID  int64 `json:"job_id"`
}

// writeAttemptMeta 记录工作区所属的仓库（按仓库清理时用到）；尽力而为。
func writeAttemptMeta(root string, m attemptMeta) {
	b, err := json.Marshal(m)
	if err == nil {
		_ = os.WriteFile(filepath.Join(root, attemptMetaName), b, 0o600)
	}
}

func readAttemptRepo(root string) int64 {
	b, err := os.ReadFile(filepath.Join(root, attemptMetaName))
	if err != nil {
		return 0
	}
	var m attemptMeta
	if json.Unmarshal(b, &m) != nil {
		return 0
	}
	return m.RepoID
}

// blockUsage 按块数和块大小算出总量和可用量。块大小不是正数时（文件系统报告的值不合理）按查不到处理，不用它算出的
// 容量做判断。
func blockUsage(blocks, avail uint64, bsize int64) (total, free int64, ok bool) {
	if bsize <= 0 {
		return 0, 0, false
	}
	return int64(blocks) * bsize, int64(avail) * bsize, true //nolint:gosec // 块数远小于 int64 的范围
}

// GCFailure 是一个没有删除成功的对象。
type GCFailure struct {
	Kind  string `json:"kind"`
	Path  string `json:"path"`
	Error string `json:"error"`
}

// GCReport 是一次清理（GC 或清理请求）的结果。
type GCReport struct {
	At           time.Time   `json:"at"`
	Removed      int         `json:"removed"`
	RemovedBytes int64       `json:"removed_bytes"`
	Failures     []GCFailure `json:"failures,omitempty"`
	// Notes 是需要告诉用户的说明，例如因为服务正在运行而跳过的容量回收。
	Notes []string `json:"notes,omitempty"`
}

// Err 在有对象没有删除成功时返回错误。
func (r *GCReport) Err() error {
	if len(r.Failures) == 0 {
		return nil
	}
	return fmt.Errorf("%d 个对象没有删除成功（详见上面的列表；下次清理时重试）", len(r.Failures))
}

func (r *GCReport) fail(kind, p string, err error) {
	r.Failures = append(r.Failures, GCFailure{Kind: kind, Path: p, Error: err.Error()})
}

// removeItem 删除一项缓存并记录结果，返回是否删除成功。
func (r *GCReport) removeItem(ctx context.Context, rm *remover, it *cacheItem) bool {
	if it.buildkitVol != "" {
		return r.removeBuildkitSlot(ctx, rm, it)
	}
	n, err := rm.remove(ctx, it.path)
	if err != nil {
		r.fail(it.kind, it.path, err)
		return false
	}
	r.Removed++
	r.RemovedBytes += max(n, it.size)
	return true
}

// removeBuildkitSlot 以非阻塞 flock 确认槽位空闲后，先删除对应 Docker 缓存卷，再释放锁并删除槽位锁文件。
func (r *GCReport) removeBuildkitSlot(ctx context.Context, rm *remover, it *cacheItem) bool {
	if err := rm.checkManaged(it.path); err != nil {
		r.fail(it.kind, it.path, err)
		return false
	}
	unlock, locked, err := tryFlockExisting(it.path)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if err != nil {
		r.fail(it.kind, it.path, err)
		return false
	}
	if !locked {
		return false
	}
	if rm.docker != "" {
		out, derr := dockerGC(ctx, rm.docker, "volume", "rm", "-f", it.buildkitVol)
		if derr != nil && !strings.Contains(strings.ToLower(out+derr.Error()), "no such volume") {
			unlock()
			r.fail(it.kind, it.path, derr)
			return false
		}
	}
	unlock()
	n, err := rm.remove(ctx, it.path)
	if err != nil {
		r.fail(it.kind, it.path, err)
		return false
	}
	r.Removed++
	r.RemovedBytes += max(n, it.size)
	return true
}

// failures 转换为上报的格式。
func (r *GCReport) failures(cfg *Config) []*runnerv1.CacheFailure {
	out := make([]*runnerv1.CacheFailure, 0, len(r.Failures))
	for _, f := range r.Failures {
		p := relToAny(f.Path, cfg.cacheDir(), cfg.Dir)
		out = append(out, &runnerv1.CacheFailure{Kind: f.Kind, Path: p, Error: f.Error})
	}
	return out
}

func relToAny(p string, bases ...string) string {
	for _, base := range bases {
		if base == "" {
			continue
		}
		if rel, err := filepath.Rel(base, p); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			return filepath.ToSlash(rel)
		}
	}
	return p
}

// saveGCReport 把上一次清理的结果写到缓存目录的 gc.json（尽力而为）。
func saveGCReport(cfg *Config, r *GCReport) {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return
	}
	if os.MkdirAll(cfg.cacheDir(), 0o755) != nil {
		return
	}
	_ = runnerkit.WriteFileAtomic(cfg.cachePath(gcFileName), b, 0o644)
}

// LoadGCReport 读取上一次清理的结果；没有时返回 nil。
func LoadGCReport(cfg *Config) *GCReport {
	b, err := os.ReadFile(cfg.cachePath(gcFileName))
	if err != nil {
		return nil
	}
	var r GCReport
	if json.Unmarshal(b, &r) != nil {
		return nil
	}
	return &r
}

// evictable 是可以为了容量删除的项（镜像和服务日志不在其中），按删除的先后排列：先是缓存，从最久没用的删起；
// 装好的 runtime 排在最后（同样从最久没用的删起）——缓存删了只是下次慢一点，runtime 删了要重新下载、安装。
func evictable(items []*cacheItem) []*cacheItem {
	out := slices.Clone(items)
	slices.SortStableFunc(out, func(a, b *cacheItem) int {
		if ar, br := a.installedRuntime(), b.installedRuntime(); ar != br {
			if ar {
				return 1
			}
			return -1
		}
		return a.lastUsed.Compare(b.lastUsed)
	})
	return out
}

// evict 按容量回收（只在没有正在执行的 job 时调用）：超过 toolcache_max_size 的 toolcache 目录整个删除；
// 装好的 runtime 总量超过 runtime_max_size 时从最久没用的删起；
// 总量超过 cache_max_size、或磁盘使用率超过高水位时，按 evictable 的顺序删除，直到满足预算和低水位。
// 磁盘使用率由 usage 读取（GCOptions.DiskUsage）。返回剩下的项。
func evict(ctx context.Context, cfg *Config, rm *remover, items []*cacheItem, usage func(string) (int64, int64, bool), rep *GCReport) []*cacheItem {
	removed := map[*cacheItem]bool{}
	limit := cfg.toolcacheMaxBytes()
	for _, it := range items {
		if it.kind == kindToolcache && it.size > limit {
			if rep.removeItem(ctx, rm, it) {
				removed[it] = true
			}
		}
	}
	var runtimes []*cacheItem
	for _, it := range items {
		if it.installedRuntime() {
			runtimes = append(runtimes, it)
		}
	}
	// runtime 总量的上限：从最久没用的删起（规则在 toolchain 中）
	toolchain.EvictLRU(runtimes, func(it *cacheItem) (int64, time.Time) { return it.size, it.lastUsed }, cfg.runtimeMaxBytes(),
		func(it *cacheItem) bool {
			if !rep.removeItem(ctx, rm, it) {
				return false
			}
			removed[it] = true
			return true
		})
	var total int64
	for _, it := range items {
		if !removed[it] {
			total += it.size
		}
	}
	// 需要释放的字节数：总量预算和磁盘水位中要求较多的那个
	var need int64
	if maxBytes := cfg.cacheMaxBytes(); maxBytes > 0 && total > maxBytes {
		need = total - maxBytes
	}
	_, low := cfg.diskWatermarks()
	if dt, free, ok := usage(cfg.cacheDir()); ok && cfg.diskAboveHighWatermark(dt, free) {
		used := dt - free
		need = max(need, used-dt*int64(low)/100)
	}
	for _, it := range evictable(items) {
		if need <= 0 {
			break
		}
		if removed[it] {
			continue
		}
		if rep.removeItem(ctx, rm, it) {
			removed[it] = true
			need -= it.size
		}
	}
	if need > 0 {
		rep.Notes = append(rep.Notes, fmt.Sprintf("本地缓存已全部删除，仍需释放约 %d MiB（磁盘上的其他数据，例如 docker 镜像和构建缓存，不由 Kiln 管理）", need>>20))
	}
	return slices.DeleteFunc(items, func(it *cacheItem) bool { return removed[it] })
}

// buildReport 生成上报给 Server 的清单：CAS 对象汇总为一项。
func buildReport(cfg *Config, items []*cacheItem, images imageUsage, imageSizes map[string]int64, last *GCReport) *runnerv1.CacheReport {
	rep := &runnerv1.CacheReport{GeneratedAt: time.Now().Unix()}
	var casItem *cacheItem
	for _, it := range items {
		if it.kind != kindCAS {
			rep.Entries = append(rep.Entries, it.entry(cfg))
			continue
		}
		if casItem == nil {
			casItem = &cacheItem{kind: kindCAS, name: "objects", path: cfg.cachePath(casDirName)}
		}
		casItem.size += it.size
		if it.lastUsed.After(casItem.lastUsed) {
			casItem.lastUsed = it.lastUsed
		}
	}
	if casItem != nil {
		e := casItem.entry(cfg)
		e.ExpiresAt = 0 // 每个对象各自到期
		rep.Entries = append(rep.Entries, e)
	}
	for _, img := range slices.Sorted(maps.Keys(images)) {
		at := images[img]
		rep.Entries = append(rep.Entries, &runnerv1.CacheEntry{
			Kind: kindImage, Name: img, SizeBytes: imageSizes[img], LastUsedAt: at.Unix(), ExpiresAt: at.Add(CacheRetention).Unix(),
		})
	}
	slices.SortStableFunc(rep.Entries, func(a, b *runnerv1.CacheEntry) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.RepoId, b.RepoId), cmp.Compare(a.Path, b.Path), cmp.Compare(a.Name, b.Name))
	})
	if total, free, ok := diskUsage(cfg.cacheDir()); ok {
		rep.DiskTotalBytes, rep.DiskFreeBytes = total, free
	}
	if last != nil {
		rep.GcAt = last.At.Unix()
		rep.GcRemoved = int64(last.Removed)
		rep.GcRemovedBytes = last.RemovedBytes
		rep.GcFailures = last.failures(cfg)
	}
	return rep
}

// matchPurge 判断缓存项是否在清理请求的范围内。
func matchPurge(p *runnerv1.CachePurge, kind string, repoID int64, domain string) bool {
	if len(p.Kinds) > 0 && !slices.Contains(p.Kinds, kind) {
		return false
	}
	if p.RepoId != 0 && repoID != p.RepoId {
		return false
	}
	if p.Domain != "" && domain != p.Domain {
		return false
	}
	return true
}

// Purge 执行一个缓存清理请求（只在没有正在执行的 job 时调用）：删除范围内的缓存项和镜像。
func Purge(ctx context.Context, cfg *Config, rm *remover, p *runnerv1.CachePurge) *GCReport {
	rep := &GCReport{At: time.Now()}
	items, err := scanCache(ctx, cfg)
	if err != nil {
		rep.fail("", cfg.cacheDir(), err)
	}
	for _, it := range items {
		if matchPurge(p, it.kind, it.repoID, it.domain) {
			rep.removeItem(ctx, rm, it)
		}
	}
	if rm.docker != "" && matchPurge(p, kindImage, 0, "") {
		removeImages(ctx, cfg, rm.docker, func(string, time.Time) bool { return true }, rep)
	}
	return rep
}

// removeImages 删除 images.json 中 match 返回 true 的镜像（不加 -f：还有容器在用时失败，记为失败，下次再试）。
func removeImages(ctx context.Context, cfg *Config, docker string, match func(img string, at time.Time) bool, rep *GCReport) []string {
	unlock, err := lockImages(cfg)
	if err != nil {
		if rep != nil {
			rep.fail(kindImage, cfg.cachePath(imagesFileName), err)
		}
		return nil
	}
	defer unlock()
	path := cfg.cachePath(imagesFileName)
	m := loadImages(path)
	var removed []string
	for _, img := range slices.Sorted(maps.Keys(m)) {
		if !match(img, m[img]) {
			continue
		}
		out, err := dockerGC(ctx, docker, "image", "rm", img)
		if err != nil && !strings.Contains(strings.ToLower(out+err.Error()), "no such image") {
			if rep != nil {
				rep.fail(kindImage, img, err)
			}
			continue
		}
		delete(m, img)
		removed = append(removed, img)
		if rep != nil {
			rep.Removed++
		}
	}
	if len(removed) > 0 {
		if err := m.save(path); err != nil && rep != nil {
			rep.fail(kindImage, path, err)
		}
	}
	return removed
}

// imageSizes 返回 images.json 中各镜像的大小（docker 不可用或镜像已不存在时没有）。
func imageSizes(ctx context.Context, docker string, images imageUsage) map[string]int64 {
	out := map[string]int64{}
	if docker == "" {
		return out
	}
	for img := range images {
		s, err := dockerGC(ctx, docker, "image", "inspect", "--format", "{{.Size}}", img)
		if err != nil {
			continue
		}
		if n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil {
			out[img] = n
		}
	}
	return out
}

// Inventory 返回缓存目录的缓存清单（含 images.json 中的镜像和上一次清理的结果）。docker 为空时不读取镜像大小。
func Inventory(ctx context.Context, cfg *Config, docker string) (*runnerv1.CacheReport, error) {
	items, err := scanCache(ctx, cfg)
	images := imageUsage{}
	if _, serr := os.Stat(cfg.cacheDir()); serr == nil {
		unlock, lerr := lockImages(cfg)
		if lerr != nil {
			return nil, lerr
		}
		images = loadImages(cfg.cachePath(imagesFileName))
		unlock()
	}
	return buildReport(cfg, items, images, imageSizes(ctx, docker, images), LoadGCReport(cfg)), err
}
