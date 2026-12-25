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

// InstallProgress 是安装过程中的阶段与下载进度。Total 小于等于 0 表示总大小未知。
type InstallProgress struct {
	Stage    string
	Received int64
	Total    int64
}

type installProgressKey struct{}

const downloadBufSize = 32 << 10

// ContextWithInstallProgress 把安装进度回调放进 ctx。回调可能被并发调用，由调用方保证安全。
func ContextWithInstallProgress(ctx context.Context, fn func(InstallProgress)) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, installProgressKey{}, fn)
}

func reportInstallProgress(ctx context.Context, p InstallProgress) {
	fn, _ := ctx.Value(installProgressKey{}).(func(InstallProgress))
	if fn != nil {
		fn(p)
	}
}

// Reused 判断 root 下是否已有该 digest 的完整安装。
func Reused(root, digest string) bool {
	if !cas.ValidDigest(digest) {
		return false
	}
	_, err := readMeta(filepath.Join(root, strings.TrimPrefix(digest, cas.DigestPrefix)))
	return err == nil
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
		return nil, errors.New("v0 只支持内置 runtime（go、node、pnpm、bun）")
	}
	if !cas.ValidDigest(ref.Digest) {
		return nil, fmt.Errorf("digest 无效：%s", ref.Digest)
	}
	hex := strings.TrimPrefix(ref.Digest, cas.DigestPrefix)
	dir := filepath.Join(root, hex)
	if m, err := readMeta(dir); err == nil {
		return &Installed{Dir: dir, Meta: m, Reused: true}, nil
	}
	reportInstallProgress(ctx, InstallProgress{Stage: StageLock})
	unlock, err := lockInstall(ctx, root, hex)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if m, err := readMeta(dir); err == nil {
		return &Installed{Dir: dir, Meta: m, Reused: true}, nil
	}

	primary := ins.sources.Resolve(ref.Name)
	in, err := ins.installFromSource(ctx, root, dir, imp, ref, primary)
	if err == nil {
		return in, nil
	}
	se, hasStage := errors.AsType[*stageError](err)
	canFallback := ins.sources.FallbackToOfficial && !primary.IsOfficial && ctx.Err() == nil && hasStage && se.retriable
	if !canFallback {
		return nil, err
	}

	notice := &FallbackNotice{
		FromSource: primary.Redacted,
		Stage:      se.stage,
		Reason:     se.err.Error(),
	}
	official := OfficialResolvedSource(ref.Name)
	fallbackInstalled, fallbackErr := ins.installFromSource(ctx, root, dir, imp, ref, official)
	if fallbackErr != nil {
		return nil, &FallbackError{Notice: notice, Err: fallbackErr}
	}
	fallbackInstalled.Fallback = notice
	return fallbackInstalled, nil
}

type FallbackError struct {
	Notice *FallbackNotice
	Err    error
}

func (e *FallbackError) Error() string {
	return fmt.Sprintf("源 %s %s失败（%s）；回退官方源失败：%v", e.Notice.FromSource, e.Notice.Stage, e.Notice.Reason, e.Err)
}

func (e *FallbackError) Unwrap() error { return e.Err }

func (ins *Installer) installFromSource(
	ctx context.Context,
	root, dir string,
	imp importer,
	ref Ref,
	resolved ResolvedSource,
) (*Installed, error) {
	sc, err := ins.scopeFor(resolved)
	if err != nil {
		return nil, err
	}
	in, err := ins.installWithScope(ctx, sc, root, dir, imp, ref)
	if err != nil && ref.Name == "go" {
		ins.invalidateGoIndex(sc.cleanBase + "/?mode=json&include=all")
	}
	return in, err
}

func (ins *Installer) installWithScope(
	ctx context.Context,
	sc *sourceScope,
	root, dir string,
	imp importer,
	ref Ref,
) (*Installed, error) {
	reportInstallProgress(ctx, InstallProgress{Stage: StageLookup})
	art, err := imp.artifactWith(ctx, sc, ref.Version, ref.Platform)
	if err != nil {
		return nil, err
	}
	if art.SHA256 != "" {
		if got := cas.DigestPrefix + strings.ToLower(art.SHA256); got != ref.Digest {
			return nil, sc.fail(StageVerify, false, fmt.Errorf("校验清单中的 digest 为 %s，与 lockfile 中的 %s 不一致", got, ref.Digest))
		}
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	archive, err := downloadVerified(ctx, sc, root, art.URL, ref.Digest)
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(archive) }()

	tmpDir, err := os.MkdirTemp(root, ".extract-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	if err := os.Chmod(tmpDir, 0o755); err != nil { //nolint:gosec // runtime 目录需要所有用户可读
		return nil, err
	}
	reportInstallProgress(ctx, InstallProgress{Stage: StageExtract})
	if err := extract(archive, art.Format, art.Strip, tmpDir); err != nil {
		return nil, sc.fail(StageExtract, false, fmt.Errorf("解包 %s：%w", redact.URL(art.URL), err))
	}
	if err := imp.PostExtract(tmpDir); err != nil {
		return nil, sc.fail(StageExtract, false, err)
	}
	m := &Meta{Name: ref.Name, Version: ref.Version, Platform: ref.Platform, Digest: ref.Digest, Env: imp.Env()}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(tmpDir, metaFile), b, 0o644); err != nil {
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
	reportInstallProgress(ctx, InstallProgress{Stage: StageVerify})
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
	reportInstallProgress(ctx, InstallProgress{Stage: StageDownload})
	resp, err := sc.httpGet(ctx, rawURL)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	h := sha256.New()
	total := resp.ContentLength
	reportInstallProgress(ctx, InstallProgress{Stage: StageDownload, Total: total})
	buf := make([]byte, downloadBufSize)
	var received int64
	for {
		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("下载 %s：%w", redact.URL(rawURL), sc.sanitizeErr(err))
		}
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if _, err := w.Write(buf[:n]); err != nil {
				return "", fmt.Errorf("下载 %s：%w", redact.URL(rawURL), sc.sanitizeErr(err))
			}
			_, _ = h.Write(buf[:n])
			received += int64(n)
			reportInstallProgress(ctx, InstallProgress{Stage: StageDownload, Received: received, Total: total})
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return "", fmt.Errorf("下载 %s：%w", redact.URL(rawURL), sc.sanitizeErr(readErr))
		}
	}
	return cas.FormatDigest(h.Sum(nil)), nil
}

func hashURL(ctx context.Context, rawURL, integrity string) (string, error) {
	want, ok := strings.CutPrefix(integrity, "sha512-")
	if !ok {
		return "", fmt.Errorf("%s 没有 sha512 integrity（%q），无法校验", redact.URL(rawURL), integrity)
	}
	sc, err := defaultScope("pnpm")
	if err != nil {
		return "", err
	}
	h512 := sha512.New()
	digest, err := download(ctx, sc, rawURL, h512)
	if err != nil {
		return "", err
	}
	if base64.StdEncoding.EncodeToString(h512.Sum(nil)) != want {
		return "", fmt.Errorf("%s 的 sha512 与 npm registry 的 integrity 不一致", redact.URL(rawURL))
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
