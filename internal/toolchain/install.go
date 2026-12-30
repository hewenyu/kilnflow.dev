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
	ghIndex   map[string]*indexCache[githubRelease]
}

// NewInstaller 构造使用指定下载源和 HTTP 客户端的 Installer；client 为 nil 时使用默认客户端。
func NewInstaller(sources Sources, client *http.Client) *Installer {
	return &Installer{
		sources:   sources.Normalize(),
		client:    client,
		goIndex:   map[string]*indexCache[goRelease]{},
		nodeIndex: map[string]*indexCache[nodeRelease]{},
		ghIndex:   map[string]*indexCache[githubRelease]{},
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
	if ins.goIndex == nil {
		ins.goIndex = map[string]*indexCache[goRelease]{}
	}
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
	if ins.nodeIndex == nil {
		ins.nodeIndex = map[string]*indexCache[nodeRelease]{}
	}
	c, ok := ins.nodeIndex[rawURL]
	if !ok {
		c = &indexCache[nodeRelease]{url: rawURL}
		ins.nodeIndex[rawURL] = c
	}
	return c
}

func (ins *Installer) ghIndexFor(rawURL string) *indexCache[githubRelease] {
	ins.mu.Lock()
	defer ins.mu.Unlock()
	if ins.ghIndex == nil {
		ins.ghIndex = map[string]*indexCache[githubRelease]{}
	}
	c, ok := ins.ghIndex[rawURL]
	if !ok {
		c = &indexCache[githubRelease]{url: rawURL}
		ins.ghIndex[rawURL] = c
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
	ins.ghIndex = map[string]*indexCache[githubRelease]{}
}

func validMeta(m *Meta, ref Ref) bool {
	return m != nil && m.Digest == ref.Digest && m.Name == ref.Name && m.Platform == ref.Platform && (ref.Version == "" || m.Version == ref.Version)
}

// Lookup 只读查找 root 下对应 ref 的已完整安装的 runtime（校验 .kiln-runtime.json 与 ref 一致，
// 不触发安装、不加锁、不修改 mtime）。
func Lookup(root string, ref Ref) (*Installed, bool) {
	if _, ok := importers[ref.Name]; !ok {
		return nil, false
	}
	if !cas.ValidDigest(ref.Digest) {
		return nil, false
	}
	hex := strings.TrimPrefix(ref.Digest, cas.DigestPrefix)
	dir := filepath.Join(root, hex)
	m, err := readMeta(dir)
	if err != nil || !validMeta(m, ref) {
		return nil, false
	}
	return &Installed{Dir: dir, Meta: m, Reused: true}, true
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
		return nil, errors.New("只支持内置 runtime（go、node、pnpm、bun、cmake、ninja、sccache）")
	}
	if !cas.ValidDigest(ref.Digest) {
		return nil, fmt.Errorf("digest 无效：%s", ref.Digest)
	}
	if ref.Version != "" && !validLockVersion(ref.Version) {
		return nil, fmt.Errorf("version 无效：%q", ref.Version)
	}
	hex := strings.TrimPrefix(ref.Digest, cas.DigestPrefix)
	dir := filepath.Join(root, hex)
	if m, err := readMeta(dir); err == nil && validMeta(m, ref) {
		return &Installed{Dir: dir, Meta: m, Reused: true}, nil
	}
	unlock, err := lockInstall(ctx, root, hex)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if m, err := readMeta(dir); err == nil && validMeta(m, ref) {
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
		return nil, fmt.Errorf("源 %s %s失败（%s）；回退官方源失败：%w", notice.FromSource, notice.Stage, notice.Reason, fallbackErr)
	}
	fallbackInstalled.Fallback = notice
	return fallbackInstalled, nil
}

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
	if err := extract(archive, art.Format, art.Strip, tmpDir); err != nil {
		return nil, sc.fail(StageExtract, false, fmt.Errorf("解包 %s：%w", redact.URL(art.URL), err))
	}
	if err := imp.PostExtract(tmpDir, ref.Platform); err != nil {
		return nil, sc.fail(StageExtract, false, err)
	}
	m := &Meta{Name: ref.Name, Version: ref.Version, Platform: ref.Platform, Digest: ref.Digest, Env: imp.Env(ref.Platform)}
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

const maxArchiveSize int64 = 2 << 30

func download(ctx context.Context, sc *sourceScope, rawURL string, w io.Writer) (string, error) {
	resp, err := sc.httpGet(ctx, rawURL)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, h), io.LimitReader(resp.Body, maxArchiveSize+1))
	if err != nil {
		return "", fmt.Errorf("下载 %s：%w", redact.URL(rawURL), sc.sanitizeErr(err))
	}
	if n > maxArchiveSize {
		return "", fmt.Errorf("下载 %s：超过 %d GiB 上限", redact.URL(rawURL), maxArchiveSize>>30)
	}
	return cas.FormatDigest(h.Sum(nil)), nil
}

func hashArtifact(ctx context.Context, name string, art artifact) (string, error) {
	sc, err := defaultScope(name)
	if err != nil {
		return "", err
	}
	if art.NoUpstreamChecksum {
		return download(ctx, sc, art.URL, io.Discard)
	}
	return hashURL(ctx, sc, art.URL, art.Integrity)
}

func hashURL(ctx context.Context, sc *sourceScope, rawURL, integrity string) (string, error) {
	want, ok := strings.CutPrefix(integrity, "sha512-")
	if !ok {
		return "", fmt.Errorf("%s 没有 sha512 integrity（%q），无法校验", redact.URL(rawURL), integrity)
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
	bin := filepath.Join(dir, shimDir)
	if err := os.MkdirAll(bin, 0o755); err != nil {
		return err
	}
	for name, target := range shims {
		script := fmt.Sprintf("#!/bin/sh\nexec node \"$(dirname \"$0\")/../%s\" \"$@\"\n", target)
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			return err
		}
		winTarget := strings.ReplaceAll(target, "/", `\`)
		cmdScript := fmt.Sprintf("@echo off\r\nnode \"%%~dp0\\..\\%s\" %%*\r\n", winTarget)
		if err := os.WriteFile(filepath.Join(bin, name+".cmd"), []byte(cmdScript), 0o755); err != nil {
			return err
		}
	}
	return nil
}

func linkOrCopyFile(src, dst string) error {
	if err := os.Link(src, dst); err == nil || errors.Is(err, fs.ErrExist) {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return nil
		}
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(dst)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(dst)
		return closeErr
	}
	return nil
}
