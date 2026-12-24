package toolchain

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/semver"
)

type artifact struct {
	URL       string
	SHA256    string
	Integrity string
	Format    string
	Strip     int
}

type bundle struct {
	Digest string
	Parts  []artifact
}

func singleBundle(art artifact) bundle {
	return bundle{Digest: art.SHA256, Parts: []artifact{art}}
}

// EnvSpec 是 runtime 对环境变量的设置（PLAN #12.2）。
type EnvSpec struct {
	PrependPaths []string `json:"prepend_paths,omitempty"`
	Path         string   `json:"path,omitempty"`
	Value        string   `json:"value,omitempty"`
	IsValue      bool     `json:"is_value,omitempty"`
}

type importer interface {
	PlatformIndependent(ctx context.Context, version string) (bool, error)
	platformIndependentWith(ctx context.Context, sc *sourceScope, version string) (bool, error)
	ResolveVersion(ctx context.Context, spec string) (string, error)
	resolveVersionWith(ctx context.Context, sc *sourceScope, spec string) (string, error)
	resolveSourceTool() string
	plan(ctx context.Context, version, platform string) (bundle, error)
	planWith(ctx context.Context, sc *sourceScope, version, platform string) (bundle, error)
	Env() map[string]EnvSpec
	PostExtract(dir string) error
}

var importers = map[string]importer{
	"go":   goImporter{},
	"node": nodeImporter{},
	"pnpm": pnpmImporter{},
	"bun":  bunImporter{},
	"rust": rustImporter{},
}

const (
	httpTimeout = 10 * time.Minute
	maxTextSize = 16 << 20
	userAgent   = "kiln"
)

var httpClient = &http.Client{Timeout: httpTimeout}

func defaultScope(tool string) (*sourceScope, error) {
	return defaultInstaller.scopeFor(defaultInstaller.sources.Resolve(tool))
}

type unsupportedPlatformError struct{ msg string }

func (e *unsupportedPlatformError) Error() string { return e.msg }

func unsupportedPlatformf(format string, args ...any) error {
	return &unsupportedPlatformError{msg: fmt.Sprintf(format, args...)}
}

func validArchiveFilename(name string) bool {
	return name != "" && !strings.ContainsAny(name, `/\?#`) && !strings.Contains(name, "..")
}

func shasum(text, file string) string {
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == file {
			return f[0]
		}
	}
	return ""
}

func splitPlatform(p string) (goos, goarch string, err error) {
	parts := strings.Split(p, "/")
	if len(parts) < 2 {
		return "", "", fmt.Errorf("无效的平台 %q", p)
	}
	return parts[0], parts[1], nil
}

type indexCache[T any] struct {
	url string

	mu   sync.Mutex
	data []T
}

func (c *indexCache[T]) get(ctx context.Context, sc *sourceScope, refresh bool) ([]T, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.data != nil && !refresh {
		return c.data, nil
	}
	var rels []T
	if err := sc.getJSON(ctx, c.url, &rels); err != nil {
		return nil, err
	}
	c.data = rels
	return rels, nil
}

type notInIndexError struct{ msg string }

func (e *notInIndexError) Error() string { return e.msg }

func notInIndexf(format string, args ...any) error {
	return &notInIndexError{msg: fmt.Sprintf(format, args...)}
}

func findInIndex[T, R any](ctx context.Context, sc *sourceScope, c *indexCache[T], find func([]T) (R, error)) (R, error) {
	var zero R
	rels, err := c.get(ctx, sc, false)
	if err != nil {
		return zero, err
	}
	v, err := find(rels)
	if _, ok := errors.AsType[*notInIndexError](err); !ok {
		return v, err
	}
	if rels, err = c.get(ctx, sc, true); err != nil {
		return zero, err
	}
	return find(rels)
}

type goImporter struct{}

type goRelease struct {
	Version string `json:"version"`
	Stable  bool   `json:"stable"`
	Files   []struct {
		Filename string `json:"filename"`
		OS       string `json:"os"`
		Arch     string `json:"arch"`
		SHA256   string `json:"sha256"`
		Kind     string `json:"kind"`
	} `json:"files"`
}

func (goImporter) PlatformIndependent(context.Context, string) (bool, error) { return false, nil }

func (goImporter) platformIndependentWith(context.Context, *sourceScope, string) (bool, error) {
	return false, nil
}

func (goImporter) resolveSourceTool() string { return "go" }

func (g goImporter) ResolveVersion(ctx context.Context, spec string) (string, error) {
	sc, err := defaultScope("go")
	if err != nil {
		return "", err
	}
	return g.resolveVersionWith(ctx, sc, spec)
}

func (goImporter) resolveVersionWith(ctx context.Context, sc *sourceScope, spec string) (string, error) {
	idx := sc.ins.goIndexFor(sc.cleanBase + "/?mode=json&include=all")
	v, err := findInIndex(ctx, sc, idx, func(rels []goRelease) (string, error) {
		return resolveGoVersion(rels, spec)
	})
	if err != nil {
		return "", sc.fail(StageIndex, true, err)
	}
	return v, nil
}

func resolveGoVersion(rels []goRelease, spec string) (string, error) {
	spec = strings.TrimPrefix(strings.TrimSpace(spec), "go")
	if strings.Count(spec, ".") >= 2 || strings.Contains(spec, "rc") || strings.Contains(spec, "beta") {
		for _, r := range rels {
			if strings.TrimPrefix(r.Version, "go") == spec {
				return spec, nil
			}
		}
		return "", notInIndexf("找不到 Go 版本 %s", spec)
	}
	versions := []string{}
	for _, r := range rels {
		if r.Stable {
			versions = append(versions, strings.TrimPrefix(r.Version, "go"))
		}
	}
	base, ok := semver.Parse(spec)
	if !ok {
		return "", fmt.Errorf("无法解析 Go 版本 %q", spec)
	}
	v, found := semver.Latest(versions, func(v semver.Version) bool { return v.Major == base.Major && v.Minor == base.Minor && v.Pre == "" })
	if !found {
		return "", notInIndexf("找不到 Go %s 的正式版本", spec)
	}
	return v, nil
}

func (g goImporter) plan(ctx context.Context, version, platform string) (bundle, error) {
	sc, err := defaultScope("go")
	if err != nil {
		return bundle{}, err
	}
	return g.planWith(ctx, sc, version, platform)
}

func (g goImporter) planWith(ctx context.Context, sc *sourceScope, version, platform string) (bundle, error) {
	art, err := g.artifactWith(ctx, sc, version, platform)
	if err != nil {
		return bundle{}, err
	}
	return singleBundle(art), nil
}

func (goImporter) artifactWith(ctx context.Context, sc *sourceScope, version, platform string) (artifact, error) {
	goos, goarch, err := splitPlatform(platform)
	if err != nil {
		return artifact{}, sc.fail(StageIndex, false, err)
	}
	idx := sc.ins.goIndexFor(sc.cleanBase + "/?mode=json&include=all")
	art, err := findInIndex(ctx, sc, idx, func(rels []goRelease) (artifact, error) {
		listed := false
		for _, r := range rels {
			if strings.TrimPrefix(r.Version, "go") != version {
				continue
			}
			listed = true
			for _, f := range r.Files {
				if f.OS == goos && f.Arch == goarch && f.Kind == "archive" && strings.HasSuffix(f.Filename, "."+formatTarGz) {
					if !validArchiveFilename(f.Filename) {
						return artifact{}, fmt.Errorf("索引中的文件名 %q 无效", f.Filename)
					}
					return artifact{
						URL:    sc.cleanBase + "/" + f.Filename,
						SHA256: f.SHA256,
						Format: formatTarGz,
						Strip:  1,
					}, nil
				}
			}
		}
		if !listed {
			return artifact{}, notInIndexf("没有 %s 平台的 Go %s 发行包", platform, version)
		}
		return artifact{}, unsupportedPlatformf("没有 %s 平台的 Go %s 发行包", platform, version)
	})
	if err != nil {
		_, unsupported := errors.AsType[*unsupportedPlatformError](err)
		return artifact{}, sc.fail(StageIndex, !unsupported, err)
	}
	return art, nil
}

func (goImporter) Env() map[string]EnvSpec {
	return map[string]EnvSpec{
		"PATH":        {PrependPaths: []string{"bin"}},
		"GOROOT":      {Path: "."},
		"GOTOOLCHAIN": {Value: "local", IsValue: true},
	}
}

func (goImporter) PostExtract(string) error { return nil }

type nodeImporter struct{}

type nodeRelease struct {
	Version string `json:"version"`
	LTS     any    `json:"lts"`
}

func (nodeImporter) PlatformIndependent(context.Context, string) (bool, error) { return false, nil }

func (nodeImporter) platformIndependentWith(context.Context, *sourceScope, string) (bool, error) {
	return false, nil
}

func (nodeImporter) resolveSourceTool() string { return "node" }

func (n nodeImporter) ResolveVersion(ctx context.Context, spec string) (string, error) {
	sc, err := defaultScope("node")
	if err != nil {
		return "", err
	}
	return n.resolveVersionWith(ctx, sc, spec)
}

func (nodeImporter) resolveVersionWith(ctx context.Context, sc *sourceScope, spec string) (string, error) {
	spec = strings.TrimSpace(spec)
	idx := sc.ins.nodeIndexFor(sc.cleanBase + "/index.json")
	v, err := findInIndex(ctx, sc, idx, func(rels []nodeRelease) (string, error) {
		return resolveNodeVersion(rels, spec)
	})
	if err != nil {
		return "", sc.fail(StageIndex, true, err)
	}
	return v, nil
}

func resolveNodeVersion(rels []nodeRelease, spec string) (string, error) {
	if alias, ok := strings.CutPrefix(spec, "lts"); ok && (alias == "" || alias[0] == '/') {
		return resolveNodeLTS(rels, strings.TrimPrefix(alias, "/"))
	}
	switch spec {
	case "node", "stable", "current":
		spec = "*"
	}
	versions := make([]string, 0, len(rels))
	for _, r := range rels {
		versions = append(versions, strings.TrimPrefix(r.Version, "v"))
	}
	v, ok := semver.Latest(versions, func(v semver.Version) bool { return semver.MatchRange(spec, v) })
	if !ok {
		return "", notInIndexf("找不到满足 %q 的 Node 版本", spec)
	}
	return v, nil
}

func resolveNodeLTS(rels []nodeRelease, alias string) (string, error) {
	latest := map[string]semver.Version{}
	for _, r := range rels {
		name, ok := r.LTS.(string)
		if !ok || name == "" {
			continue
		}
		v, ok := semver.Parse(strings.TrimPrefix(r.Version, "v"))
		if !ok {
			continue
		}
		key := strings.ToLower(name)
		if cur, ok := latest[key]; !ok || v.Compare(cur) > 0 {
			latest[key] = v
		}
	}
	if len(latest) == 0 {
		return "", notInIndexf("找不到 Node LTS 版本")
	}
	lines := slices.SortedFunc(maps.Values(latest), func(a, b semver.Version) int { return b.Compare(a) })
	switch {
	case alias == "" || alias == "*":
		return lines[0].Raw, nil
	case strings.HasPrefix(alias, "-"):
		n, err := strconv.Atoi(alias[1:])
		if err != nil || n < 0 {
			return "", fmt.Errorf("无效的 Node LTS 别名 lts/%s", alias)
		}
		if n >= len(lines) {
			return "", notInIndexf("找不到 Node lts/%s（只有 %d 个 LTS 系列）", alias, len(lines))
		}
		return lines[n].Raw, nil
	}
	v, ok := latest[strings.ToLower(alias)]
	if !ok {
		return "", notInIndexf("找不到代号为 %s 的 Node LTS 版本", alias)
	}
	return v.Raw, nil
}

func nodePlatform(platform string) (string, error) {
	goos, goarch, err := splitPlatform(platform)
	if err != nil {
		return "", err
	}
	var arch string
	switch goarch {
	case "arm64":
		arch = "arm64"
	case "amd64":
		arch = "x64"
	}
	if arch == "" || (goos != "darwin" && goos != "linux") {
		return "", fmt.Errorf("没有 %s 平台的 Node 发行包", platform)
	}
	return goos + "-" + arch, nil
}

func (n nodeImporter) plan(ctx context.Context, version, platform string) (bundle, error) {
	sc, err := defaultScope("node")
	if err != nil {
		return bundle{}, err
	}
	return n.planWith(ctx, sc, version, platform)
}

func (n nodeImporter) planWith(ctx context.Context, sc *sourceScope, version, platform string) (bundle, error) {
	art, err := n.artifactWith(ctx, sc, version, platform)
	if err != nil {
		return bundle{}, err
	}
	return singleBundle(art), nil
}

func (nodeImporter) artifactWith(ctx context.Context, sc *sourceScope, version, platform string) (artifact, error) {
	np, err := nodePlatform(platform)
	if err != nil {
		return artifact{}, sc.fail(StageChecksum, false, err)
	}
	file := fmt.Sprintf("node-v%s-%s.%s", version, np, formatTarGz)
	sums, err := sc.getText(ctx, fmt.Sprintf("%s/v%s/SHASUMS256.txt", sc.cleanBase, version))
	if err != nil {
		return artifact{}, sc.fail(StageChecksum, true, err)
	}
	sum := shasum(sums, file)
	if sum == "" {
		return artifact{}, sc.fail(StageChecksum, true, fmt.Errorf("SHASUMS256.txt 中没有 %s", file))
	}
	return artifact{
		URL:    fmt.Sprintf("%s/v%s/%s", sc.cleanBase, version, file),
		SHA256: sum,
		Format: formatTarGz,
		Strip:  1,
	}, nil
}

func (nodeImporter) Env() map[string]EnvSpec {
	return map[string]EnvSpec{"PATH": {PrependPaths: []string{"bin"}}}
}

func (nodeImporter) PostExtract(string) error { return nil }

type pnpmImporter struct{}

const pnpmExePrefix = "@pnpm/exe."

type pnpmManifest struct {
	Dist struct {
		Tarball   string `json:"tarball"`
		Integrity string `json:"integrity"`
	} `json:"dist"`
	OptionalDependencies map[string]string `json:"optionalDependencies"`
}

func (m *pnpmManifest) native() bool {
	for name := range m.OptionalDependencies {
		if strings.HasPrefix(name, pnpmExePrefix) {
			return true
		}
	}
	return false
}

func pnpmVersionManifest(ctx context.Context, sc *sourceScope, pkg, version string) (*pnpmManifest, error) {
	var m pnpmManifest
	if err := sc.getJSON(ctx, sc.cleanBase+"/"+pkg+"/"+version, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func (p pnpmImporter) PlatformIndependent(ctx context.Context, version string) (bool, error) {
	sc, err := defaultScope("pnpm")
	if err != nil {
		return false, err
	}
	return p.platformIndependentWith(ctx, sc, version)
}

func (pnpmImporter) platformIndependentWith(ctx context.Context, sc *sourceScope, version string) (bool, error) {
	m, err := pnpmVersionManifest(ctx, sc, "pnpm", version)
	if err != nil {
		return false, sc.fail(StageMetadata, true, err)
	}
	return !m.native(), nil
}

func (pnpmImporter) resolveSourceTool() string { return "pnpm" }

func (p pnpmImporter) ResolveVersion(ctx context.Context, spec string) (string, error) {
	sc, err := defaultScope("pnpm")
	if err != nil {
		return "", err
	}
	return p.resolveVersionWith(ctx, sc, spec)
}

func (pnpmImporter) resolveVersionWith(ctx context.Context, sc *sourceScope, spec string) (string, error) {
	return npmResolve(ctx, sc, "pnpm", spec)
}

func npmResolve(ctx context.Context, sc *sourceScope, pkg, spec string) (string, error) {
	spec = strings.TrimSpace(spec)
	if exactVersion(spec) {
		return strings.TrimPrefix(spec, "v"), nil
	}
	var meta struct {
		Versions map[string]json.RawMessage `json:"versions"`
	}
	if err := sc.getJSON(ctx, sc.cleanBase+"/"+pkg, &meta); err != nil {
		return "", sc.fail(StageMetadata, true, err)
	}
	versions := make([]string, 0, len(meta.Versions))
	for v := range meta.Versions {
		versions = append(versions, v)
	}
	v, ok := semver.Latest(versions, func(v semver.Version) bool { return semver.MatchRange(spec, v) })
	if !ok {
		return "", sc.fail(StageMetadata, true, fmt.Errorf("找不到满足 %q 的 %s 版本", spec, pkg))
	}
	return v, nil
}

func pnpmExePackage(platform string) (string, error) {
	goos, goarch, err := splitPlatform(platform)
	if err != nil {
		return "", err
	}
	var arch string
	switch goarch {
	case "arm64":
		arch = "arm64"
	case "amd64":
		arch = "x64"
	}
	if arch == "" || (goos != "darwin" && goos != "linux") {
		return "", fmt.Errorf("没有 %s 平台的 pnpm 发行包", platform)
	}
	return pnpmExePrefix + goos + "-" + arch, nil
}

func resolveNPMPackageTarball(rawTarball, cleanBase string) (string, error) {
	rawTarball = strings.TrimSpace(rawTarball)
	if rawTarball == "" {
		return "", errors.New("版本元数据缺少 dist.tarball")
	}
	if rest, ok := strings.CutPrefix(rawTarball, OfficialNPMSource+"/"); ok && cleanBase != OfficialNPMSource {
		rawTarball = cleanBase + "/" + rest
	}
	u, err := url.Parse(rawTarball)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" {
		return "", errors.New("版本元数据中的 dist.tarball 地址无效")
	}
	return rawTarball, nil
}

func (p pnpmImporter) plan(ctx context.Context, version, platform string) (bundle, error) {
	sc, err := defaultScope("pnpm")
	if err != nil {
		return bundle{}, err
	}
	return p.planWith(ctx, sc, version, platform)
}

func (p pnpmImporter) planWith(ctx context.Context, sc *sourceScope, version, platform string) (bundle, error) {
	art, err := p.artifactWith(ctx, sc, version, platform)
	if err != nil {
		return bundle{}, err
	}
	return singleBundle(art), nil
}

func (pnpmImporter) artifactWith(ctx context.Context, sc *sourceScope, version, platform string) (artifact, error) {
	pkg := "pnpm"
	if platform != anyPlatform {
		exe, err := pnpmExePackage(platform)
		if err != nil {
			return artifact{}, sc.fail(StageMetadata, false, err)
		}
		m, err := pnpmVersionManifest(ctx, sc, "pnpm", version)
		if err != nil {
			return artifact{}, sc.fail(StageMetadata, true, err)
		}
		pkg = exe
		if _, ok := m.OptionalDependencies[pkg]; !ok {
			if !m.native() {
				return artifact{}, sc.fail(
					StageMetadata,
					false,
					fmt.Errorf("pnpm %s 的发行包与平台无关，lockfile 中应为 %s 条目（运行 kiln runtime lock）", version, anyPlatform),
				)
			}
			return artifact{}, sc.fail(StageMetadata, false, fmt.Errorf("没有 %s 平台的 pnpm %s 发行包", platform, version))
		}
	}
	m, err := pnpmVersionManifest(ctx, sc, pkg, version)
	if err != nil {
		return artifact{}, sc.fail(StageMetadata, true, err)
	}
	tarball, err := resolveNPMPackageTarball(m.Dist.Tarball, sc.cleanBase)
	if err != nil {
		return artifact{}, sc.fail(StageMetadata, true, err)
	}
	return artifact{URL: tarball, Integrity: m.Dist.Integrity, Format: formatTarGz, Strip: 1}, nil
}

func (pnpmImporter) Env() map[string]EnvSpec {
	return map[string]EnvSpec{"PATH": {PrependPaths: []string{shimDir}}}
}

const pnpmNativeBin = "pnpm"

var pnpmScriptExts = []string{".cjs", ".mjs"}

func (pnpmImporter) PostExtract(dir string) error {
	isFile := func(rel string) bool {
		info, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(rel)))
		return err == nil && info.Mode().IsRegular()
	}
	if m, err := readPackageOptional(dir); err == nil && m.native() {
		return fmt.Errorf("这个版本的 pnpm 按平台发行原生可执行文件，lockfile 中的 %s 条目不能用（运行 kiln runtime lock）", anyPlatform)
	}
	for _, ext := range pnpmScriptExts {
		if isFile("bin/pnpm" + ext) {
			return writeShims(dir, map[string]string{"pnpm": "bin/pnpm" + ext, "pnpx": "bin/pnpx" + ext})
		}
	}
	if !isFile(pnpmNativeBin) {
		return errors.New("发行包中没有 pnpm 的可执行文件或入口脚本")
	}
	bin := filepath.Join(dir, shimDir)
	if err := os.MkdirAll(bin, 0o755); err != nil {
		return err
	}
	if err := os.Symlink("../"+pnpmNativeBin, filepath.Join(bin, "pnpm")); err != nil {
		return err
	}
	pnpx := "#!/bin/sh\nexec \"$(dirname \"$0\")/pnpm\" dlx \"$@\"\n"
	return os.WriteFile(filepath.Join(bin, "pnpx"), []byte(pnpx), 0o755)
}

func readPackageOptional(dir string) (*pnpmManifest, error) {
	b, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return nil, err
	}
	var m pnpmManifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

type bunImporter struct{}

func (bunImporter) PlatformIndependent(context.Context, string) (bool, error) { return false, nil }

func (bunImporter) platformIndependentWith(context.Context, *sourceScope, string) (bool, error) {
	return false, nil
}

func (bunImporter) resolveSourceTool() string { return "pnpm" }

func (b bunImporter) ResolveVersion(ctx context.Context, spec string) (string, error) {
	sc, err := defaultScope("pnpm")
	if err != nil {
		return "", err
	}
	return b.resolveVersionWith(ctx, sc, spec)
}

func (bunImporter) resolveVersionWith(ctx context.Context, sc *sourceScope, spec string) (string, error) {
	return npmResolve(ctx, sc, "bun", spec)
}

func exactVersion(spec string) bool {
	_, ok, _ := semver.IsRelease(spec)
	return ok
}

func bunTarget(platform string) (string, error) {
	goos, goarch, err := splitPlatform(platform)
	if err != nil {
		return "", err
	}
	var arch string
	switch goarch {
	case "arm64":
		arch = "aarch64"
	case "amd64":
		arch = "x64"
	}
	if arch == "" || (goos != "darwin" && goos != "linux") {
		return "", fmt.Errorf("没有 %s 平台的 Bun 发行包", platform)
	}
	t := "bun-" + goos + "-" + arch
	if strings.HasSuffix(platform, "/musl") {
		t += "-musl"
	}
	return t, nil
}

func (b bunImporter) plan(ctx context.Context, version, platform string) (bundle, error) {
	sc, err := defaultScope("bun")
	if err != nil {
		return bundle{}, err
	}
	return b.planWith(ctx, sc, version, platform)
}

func (b bunImporter) planWith(ctx context.Context, sc *sourceScope, version, platform string) (bundle, error) {
	art, err := b.artifactWith(ctx, sc, version, platform)
	if err != nil {
		return bundle{}, err
	}
	return singleBundle(art), nil
}

func (bunImporter) artifactWith(ctx context.Context, sc *sourceScope, version, platform string) (artifact, error) {
	t, err := bunTarget(platform)
	if err != nil {
		return artifact{}, sc.fail(StageChecksum, false, err)
	}
	base := fmt.Sprintf("%s/bun-v%s/", sc.cleanBase, version)
	sums, err := sc.getText(ctx, base+"SHASUMS256.txt")
	if err != nil {
		return artifact{}, sc.fail(StageChecksum, true, err)
	}
	file := t + "." + formatZip
	sum := shasum(sums, file)
	if sum == "" {
		return artifact{}, sc.fail(StageChecksum, true, fmt.Errorf("SHASUMS256.txt 中没有 %s", file))
	}
	return artifact{URL: base + file, SHA256: sum, Format: formatZip, Strip: 1}, nil
}

func (bunImporter) Env() map[string]EnvSpec {
	return map[string]EnvSpec{"PATH": {PrependPaths: []string{"."}}}
}

func (bunImporter) PostExtract(dir string) error {
	return writeShims(dir, map[string]string{"bunx": ""})
}
