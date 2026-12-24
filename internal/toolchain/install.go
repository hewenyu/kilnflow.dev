package toolchain

import (
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/redact"
)

// Ref 是 job 使用的一个 runtime。
type Ref struct {
	Name     string
	Version  string
	Platform string
	Digest   string
}

// Meta 写在解包目录中，记录 runtime 的环境变量设置。
type Meta struct {
	Name     string             `json:"name"`
	Version  string             `json:"version"`
	Platform string             `json:"platform"`
	Digest   string             `json:"digest"`
	Env      map[string]EnvSpec `json:"env"`
}

const metaFile = ".kiln-runtime.json"

const shimDir = ".kiln-bin"

// Installed 是 Install 的结果。
type Installed struct {
	Dir      string
	Meta     *Meta
	Reused   bool
	Source   string
	Fallback *FallbackNotice
}

// Installer 按配置的下载源准备 runtime，并在实例内按源地址缓存发行索引。
type Installer struct {
	sources Sources
	client  *http.Client

	mu        sync.Mutex
	goIndex   map[string]*indexCache[goRelease]
	nodeIndex map[string]*indexCache[nodeRelease]
}

// NewInstaller 构造使用指定下载源和 HTTP 客户端的 Installer；client 为 nil 时使用默认客户端。
func NewInstaller(sources Sources, client *http.Client) *Installer {
	return &Installer{
		sources:   sources.Normalize(),
		client:    client,
		goIndex:   map[string]*indexCache[goRelease]{},
		nodeIndex: map[string]*indexCache[nodeRelease]{},
	}
}

var defaultInstaller = NewInstaller(Sources{}, nil)

func (ins *Installer) baseHTTPClient() *http.Client {
	if ins.client != nil {
		return ins.client
	}
	return httpClient
}

func (ins *Installer) goIndexFor(rawURL string) *indexCache[goRelease] {
	ins.mu.Lock()
	defer ins.mu.Unlock()
	c, ok := ins.goIndex[rawURL]
	if !ok {
		c = &indexCache[goRelease]{url: rawURL}
		ins.goIndex[rawURL] = c
	}
	return c
}

func (ins *Installer) nodeIndexFor(rawURL string) *indexCache[nodeRelease] {
	ins.mu.Lock()
	defer ins.mu.Unlock()
	c, ok := ins.nodeIndex[rawURL]
	if !ok {
		c = &indexCache[nodeRelease]{url: rawURL}
		ins.nodeIndex[rawURL] = c
	}
	return c
}

func (ins *Installer) invalidateGoIndex(rawURL string) {
	ins.mu.Lock()
	defer ins.mu.Unlock()
	delete(ins.goIndex, rawURL)
}

func (ins *Installer) resetIndexes() {
	ins.mu.Lock()
	defer ins.mu.Unlock()
	ins.goIndex = map[string]*indexCache[goRelease]{}
	ins.nodeIndex = map[string]*indexCache[nodeRelease]{}
}

// Install 使用默认官方源确保 runtime 已经下载并解包到 <root>/<digest hex>。
func Install(ctx context.Context, root string, ref Ref) (*Installed, error) {
	return defaultInstaller.Install(ctx, root, ref)
}

// Install 确保 runtime 已经下载并解包到 <root>/<digest hex>：已有完整安装时直接复用，否则按源下载、用 lockfile 的
// SHA-256 校验、解包并原子改名到位。
func (ins *Installer) Install(ctx context.Context, root string, ref Ref) (*Installed, error) {
	in, err := ins.install(ctx, root, ref)
	if err != nil {
		return nil, fmt.Errorf("runtime %s@%s（%s）：%w", ref.Name, ref.Version, ref.Platform, err)
	}
	return in, nil
}

func (ins *Installer) install(ctx context.Context, root string, ref Ref) (*Installed, error) {
	imp, ok := importers[ref.Name]
	if !ok {
		return nil, fmt.Errorf("只支持内置 runtime（%s）", strings.Join(BuiltinNames(), "、"))
	}
	if !cas.ValidDigest(ref.Digest) {
		return nil, fmt.Errorf("digest 无效：%s", ref.Digest)
	}
	hex := strings.TrimPrefix(ref.Digest, cas.DigestPrefix)
	dir := filepath.Join(root, hex)
	if m, err := readMeta(dir); err == nil {
		return &Installed{Dir: dir, Meta: m, Reused: true}, nil
	}
	unlock, err := lockInstall(ctx, root, hex)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if m, err := readMeta(dir); err == nil {
		return &Installed{Dir: dir, Meta: m, Reused: true}, nil
	}

	in, notice, err := withSourceFallback(ctx, ins, ref.Name, func(sc *sourceScope) (*Installed, error) {
		in, err := ins.installWithScope(ctx, sc, root, dir, imp, ref)
		if err != nil && ref.Name == "go" {
			ins.invalidateGoIndex(sc.cleanBase + "/?mode=json&include=all")
		}
		return in, err
	})
	if err != nil {
		return nil, err
	}
	in.Fallback = notice
	return in, nil
}

func withSourceFallback[T any](
	ctx context.Context,
	ins *Installer,
	tool string,
	fn func(sc *sourceScope) (T, error),
) (T, *FallbackNotice, error) {
	var zero T
	primary := ins.sources.Resolve(tool)
	sc, err := ins.scopeFor(primary)
	if err != nil {
		return zero, nil, err
	}
	val, err := fn(sc)
	if err == nil {
		return val, nil, nil
	}
	se, hasStage := errors.AsType[*stageError](err)
	canFallback := ins.sources.FallbackToOfficial && !primary.IsOfficial && ctx.Err() == nil && hasStage && se.retriable
	if !canFallback {
		return zero, nil, err
	}

	notice := &FallbackNotice{
		FromSource: primary.Redacted,
		Stage:      se.stage,
		Reason:     se.err.Error(),
	}
	officialScope, err := ins.scopeFor(OfficialResolvedSource(tool))
	if err != nil {
		return zero, nil, err
	}
	fallbackVal, fallbackErr := fn(officialScope)
	if fallbackErr != nil {
		return zero, nil, fmt.Errorf("源 %s %s失败（%s）；回退官方源失败：%w", notice.FromSource, notice.Stage, notice.Reason, fallbackErr)
	}
	return fallbackVal, notice, nil
}

func (ins *Installer) installWithScope(
	ctx context.Context,
	sc *sourceScope,
	root, dir string,
	imp importer,
	ref Ref,
) (*Installed, error) {
	b, err := imp.planWith(ctx, sc, ref.Version, ref.Platform)
	if err != nil {
		return nil, err
	}
	if b.Digest != "" {
		if got := cas.DigestPrefix + strings.ToLower(b.Digest); got != ref.Digest {
			return nil, sc.fail(StageVerify, false, fmt.Errorf("校验清单中的 digest 为 %s，与 lockfile 中的 %s 不一致", got, ref.Digest))
		}
	}
	if len(b.Parts) == 0 {
		return nil, sc.fail(StageMetadata, false, errors.New("未找到任何发行包"))
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}

	tmpDir, err := os.MkdirTemp(root, ".extract-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	if err := os.Chmod(tmpDir, 0o755); err != nil { //nolint:gosec // runtime 目录需要所有用户可读
		return nil, err
	}
	remain := maxExtractSize
	for _, part := range b.Parts {
		wantDigest := ref.Digest
		if part.SHA256 != "" {
			wantDigest = cas.DigestPrefix + strings.ToLower(part.SHA256)
		}
		archive, err := downloadVerified(ctx, sc, root, part.URL, wantDigest)
		if err != nil {
			return nil, err
		}
		extractErr := extractWithBudget(archive, part.Format, part.Strip, tmpDir, &remain)
		_ = os.Remove(archive)
		if extractErr != nil {
			return nil, sc.fail(StageExtract, false, fmt.Errorf("解包 %s：%w", redact.URL(part.URL), extractErr))
		}
	}
	if err := imp.PostExtract(tmpDir); err != nil {
		return nil, sc.fail(StageExtract, false, err)
	}
	m := &Meta{Name: ref.Name, Version: ref.Version, Platform: ref.Platform, Digest: ref.Digest, Env: imp.Env()}
	metaBytes, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(tmpDir, metaFile), metaBytes, 0o644); err != nil {
		return nil, err
	}
	_ = os.RemoveAll(dir)
	if err := os.Rename(tmpDir, dir); err != nil {
		return nil, err
	}
	return &Installed{Dir: dir, Meta: m, Source: sc.resolved.Redacted}, nil
}

func downloadVerified(ctx context.Context, sc *sourceScope, dir, rawURL, want string) (string, error) {
	f, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return "", err
	}
	digest, dlErr := download(ctx, sc, rawURL, f)
	cerr := f.Close()
	if dlErr != nil {
		_ = os.Remove(f.Name())
		return "", sc.fail(StageDownload, true, dlErr)
	}
	if cerr != nil {
		_ = os.Remove(f.Name())
		return "", cerr
	}
	if digest != want {
		_ = os.Remove(f.Name())
		return "", sc.fail(StageVerify, false, fmt.Errorf("发行包的 digest 为 %s，与 lockfile 中的 %s 不一致", digest, want))
	}
	return f.Name(), nil
}

func readMeta(dir string) (*Meta, error) {
	b, err := os.ReadFile(filepath.Join(dir, metaFile))
	if err != nil {
		return nil, err
	}
	var m Meta
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func download(ctx context.Context, sc *sourceScope, rawURL string, w io.Writer) (string, error) {
	resp, err := sc.httpGet(ctx, rawURL)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(w, h), resp.Body); err != nil {
		return "", fmt.Errorf("下载 %s：%w", redact.URL(rawURL), sc.sanitizeErr(err))
	}
	return cas.FormatDigest(h.Sum(nil)), nil
}

func hashURL(ctx context.Context, rawURL, integrity string) (string, error) {
	sc, err := defaultScope("pnpm")
	if err != nil {
		return "", err
	}
	return hashURLWith(ctx, sc, rawURL, integrity)
}

func hashURLWith(ctx context.Context, sc *sourceScope, rawURL, integrity string) (string, error) {
	want, ok := strings.CutPrefix(integrity, "sha512-")
	if !ok {
		return "", sc.fail(StageVerify, false, fmt.Errorf("%s 没有 sha512 integrity（%q），无法校验", redact.URL(rawURL), integrity))
	}
	h512 := sha512.New()
	digest, err := download(ctx, sc, rawURL, h512)
	if err != nil {
		return "", sc.fail(StageDownload, true, err)
	}
	if base64.StdEncoding.EncodeToString(h512.Sum(nil)) != want {
		return "", sc.fail(StageVerify, false, fmt.Errorf("%s 的 sha512 与 npm registry 的 integrity 不一致", redact.URL(rawURL)))
	}
	return digest, nil
}

func writeShims(dir string, shims map[string]string) error {
	for name, target := range shims {
		if target == "" {
			if err := os.Symlink("bun", filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
			continue
		}
		bin := filepath.Join(dir, shimDir)
		if err := os.MkdirAll(bin, 0o755); err != nil {
			return err
		}
		script := fmt.Sprintf("#!/bin/sh\nexec node \"$(dirname \"$0\")/../%s\" \"$@\"\n", target)
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			return err
		}
	}
	return nil
}
