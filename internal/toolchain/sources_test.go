package toolchain

import (
	"archive/tar"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cas"
)

func TestSources_Validate(t *testing.T) {
	t.Parallel()
	valid := []struct {
		name string
		src  Sources
	}{
		{"零值", Sources{}},
		{"显式 official", Sources{Default: "official", Go: "official", Node: "official", Pnpm: "official", Bun: "official"}},
		{"单项镜像与回退", Sources{Node: "https://npmmirror.com/mirrors/node/", Pnpm: "https://registry.npmmirror.com", FallbackToOfficial: true}},
		{"带凭据的局域网缓存代理", Sources{Default: "http://deploy:s3cr3t-pass@192.168.1.10:8081/proxy"}},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := tc.src.Validate(); err != nil {
				t.Errorf("Validate(%+v) = %v，期望通过", tc.src, err)
			}
		})
	}

	invalid := []struct {
		name string
		src  Sources
		want string
	}{
		{"不支持的 scheme", Sources{Node: "ftp://user:secretpw@mirror.example.com/node"}, "scheme"},
		{"无 scheme", Sources{Go: "golang.google.cn/dl"}, "scheme"},
		{"缺少主机名", Sources{Pnpm: "https://:443/npm"}, "主机名"},
		{"带查询参数", Sources{Bun: "https://user:secretpw@mirror.example.com/bun?x=1"}, "查询参数"},
		{"带末尾问号", Sources{Default: "https://user:secretpw@mirror.example.com?"}, "查询参数"},
		{"带 fragment", Sources{Node: "https://user:secretpw@mirror.example.com/node#v24"}, "fragment"},
		{"非法 URL 转义", Sources{Default: "https://user:secretpw%zz@mirror.example.com"}, "不是合法的 URL"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := tc.src.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate = %v，期望包含 %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "secretpw") {
				t.Errorf("错误暴露了密码：%v", err)
			}
		})
	}
}

func TestSources_ResolveAndSummary(t *testing.T) {
	t.Parallel()
	if got := (Sources{}).Summary(); got != "官方源（go、node、pnpm、bun、cmake、ninja、sccache）" {
		t.Errorf("空配置 Summary = %q", got)
	}

	s := Sources{
		Default:            "https://admin:topsecret@proxy.corp.example.com/cache/",
		Go:                 "official",
		Node:               "https://npmmirror.com/mirrors/node/",
		Pnpm:               "https://tok_secret@npm.corp.example.com/registry/",
		FallbackToOfficial: true,
	}

	if got := s.Resolve("go"); !got.IsOfficial || got.BaseURL != OfficialGoSource || got.Redacted != OfficialGoSource {
		t.Errorf("go 单项切回官方源 = %+v", got)
	}
	if got := s.Resolve("node"); got.IsOfficial || got.BaseURL != "https://npmmirror.com/mirrors/node" {
		t.Errorf("node 单项镜像覆盖 = %+v", got)
	}
	if got := s.Resolve("pnpm"); got.IsOfficial || got.BaseURL != "https://tok_secret@npm.corp.example.com/registry" || got.Redacted != "https://***@npm.corp.example.com/registry" {
		t.Errorf("pnpm 带凭据覆盖 = %+v", got)
	}
	wantBun := "https://admin:topsecret@proxy.corp.example.com/cache/" + OfficialBunSource
	wantBunRedacted := "https://***@proxy.corp.example.com/cache/" + OfficialBunSource
	if got := s.Resolve("bun"); got.IsOfficial || got.BaseURL != wantBun || got.Redacted != wantBunRedacted {
		t.Errorf("bun 继承机器默认代理 = %+v", got)
	}

	summary := s.Summary()
	if strings.Contains(summary, "topsecret") || strings.Contains(summary, "tok_secret") || strings.Contains(summary, "admin") {
		t.Errorf("Summary 暴露了凭据：%s", summary)
	}
	for _, want := range []string{
		"默认代理=https://***@proxy.corp.example.com/cache",
		"go=official",
		"node=https://npmmirror.com/mirrors/node",
		"pnpm=https://***@npm.corp.example.com/registry",
		"回退官方源=开启",
	} {
		if !strings.Contains(summary, want) {
			t.Errorf("Summary = %q，缺少 %q", summary, want)
		}
	}
}

func TestInstaller_ColdInstallFromMirrorsWhenOfficialUnreachable(t *testing.T) {
	f := newFakeUpstream(t)

	goTar := goTarball(t, "1.27.3")
	nodeTar := tarGzBytes(t, []tarEntry{
		{name: "node-v24.24.0-darwin-arm64/bin/node", typ: tar.TypeReg, mode: 0o755, body: "#!/bin/sh\necho node24\n"},
	})
	pnpmNativeTar := tarGzBytes(t, []tarEntry{
		{name: "package/package.json", typ: tar.TypeReg, body: `{"name":"@pnpm/exe.darwin-arm64"}`},
		{name: "package/pnpm", typ: tar.TypeReg, mode: 0o755, body: "#!/bin/sh\necho pnpm-native\n"},
	})
	bunZip := zipBytes(t, []zipEntry{
		{name: "bun-darwin-aarch64/", mode: fs.ModeDir | 0o755},
		{name: "bun-darwin-aarch64/bun", mode: 0o755, body: "#!/bin/sh\necho bun1\n"},
	})

	f.setJSON(t, "https://gomirror.example.test/dl/", []map[string]any{
		{
			"version": "go1.27.3",
			"stable":  true,
			"files": []map[string]any{{
				"filename": "go1.27.3.darwin-arm64.tar.gz",
				"os":       "darwin",
				"arch":     "arm64",
				"kind":     "archive",
				"sha256":   sha256Hex(goTar),
			}},
		},
	})
	f.set(t, "https://gomirror.example.test/dl/go1.27.3.darwin-arm64.tar.gz", goTar)

	f.set(t, "https://npmmirror.example.test/mirrors/node/v24.24.0/SHASUMS256.txt",
		fmt.Appendf(nil, "%s  node-v24.24.0-darwin-arm64.tar.gz\n", sha256Hex(nodeTar)))
	f.set(t, "https://npmmirror.example.test/mirrors/node/v24.24.0/node-v24.24.0-darwin-arm64.tar.gz", nodeTar)

	f.setJSON(t, "https://npm-cache.example.test/pnpm/12.14.0", map[string]any{
		"optionalDependencies": map[string]any{"@pnpm/exe.darwin-arm64": "12.14.0"},
	})
	f.setJSON(t, "https://npm-cache.example.test/@pnpm/exe.darwin-arm64/12.14.0", map[string]any{
		"dist": map[string]any{
			"tarball":   "https://registry.npmjs.org/@pnpm/exe.darwin-arm64/-/exe.darwin-arm64-12.14.0.tgz",
			"integrity": sha512Integrity(pnpmNativeTar),
		},
	})
	f.set(t, "https://npm-cache.example.test/@pnpm/exe.darwin-arm64/-/exe.darwin-arm64-12.14.0.tgz", pnpmNativeTar)

	f.set(t, "https://bunmirror.example.test/bun/bun-v1.1.30/SHASUMS256.txt",
		fmt.Appendf(nil, "%s  bun-darwin-aarch64.zip\n", sha256Hex(bunZip)))
	f.set(t, "https://bunmirror.example.test/bun/bun-v1.1.30/bun-darwin-aarch64.zip", bunZip)

	ins := NewInstaller(Sources{
		Go:   "https://gomirror.example.test/dl",
		Node: "https://npmmirror.example.test/mirrors/node",
		Pnpm: "https://npm-cache.example.test",
		Bun:  "https://bunmirror.example.test/bun",
	}, nil)

	root := t.TempDir()
	refs := []Ref{
		{Name: "go", Version: "1.27.3", Platform: "darwin/arm64", Digest: cas.Digest(goTar)},
		{Name: "node", Version: "24.24.0", Platform: "darwin/arm64", Digest: cas.Digest(nodeTar)},
		{Name: "pnpm", Version: "12.14.0", Platform: "darwin/arm64", Digest: cas.Digest(pnpmNativeTar)},
		{Name: "bun", Version: "1.1.30", Platform: "darwin/arm64", Digest: cas.Digest(bunZip)},
	}
	wantSources := []string{
		"https://gomirror.example.test/dl",
		"https://npmmirror.example.test/mirrors/node",
		"https://npm-cache.example.test",
		"https://bunmirror.example.test/bun",
	}
	for i, ref := range refs {
		in, err := ins.Install(context.Background(), root, ref)
		if err != nil {
			t.Fatalf("冷安装 %s 失败：%v", ref.Name, err)
		}
		if in.Reused || in.Source != wantSources[i] {
			t.Errorf("第 %d 项 = %+v，期望 Source=%q", i, in, wantSources[i])
		}
	}
	if q := f.lastQuery(t, "https://gomirror.example.test/dl/"); q != "mode=json&include=all" {
		t.Errorf("Go 索引查询参数 = %q，期望 mode=json&include=all", q)
	}

	f.mu.Lock()
	hits := f.hits
	f.mu.Unlock()
	for hostPath := range hits {
		for _, officialHost := range []string{"go.dev/", "nodejs.org/", "registry.npmjs.org/", "github.com/"} {
			if strings.HasPrefix(hostPath, officialHost) {
				t.Errorf("配置镜像后仍访问了官方源：%s", hostPath)
			}
		}
	}
}

func TestInstaller_DefaultProxyAndPerToolOverride(t *testing.T) {
	f := newFakeUpstream(t)

	goTar := goTarball(t, "1.27.3")
	nodeTar := tarGzBytes(t, []tarEntry{
		{name: "node-v24.24.0-darwin-arm64/bin/node", typ: tar.TypeReg, mode: 0o755, body: "node"},
	})
	bunZip := zipBytes(t, []zipEntry{
		{name: "bun-darwin-aarch64/", mode: fs.ModeDir | 0o755},
		{name: "bun-darwin-aarch64/bun", mode: 0o755, body: "bun"},
	})

	f.setJSON(t, "https://go.dev/dl/", []map[string]any{{
		"version": "go1.27.3", "stable": true,
		"files": []map[string]any{{"filename": "go1.27.3.darwin-arm64.tar.gz", "os": "darwin", "arch": "arm64", "kind": "archive", "sha256": sha256Hex(goTar)}},
	}})
	f.set(t, "https://go.dev/dl/go1.27.3.darwin-arm64.tar.gz", goTar)

	f.set(t, "https://npmmirror.example.test/node/v24.24.0/SHASUMS256.txt",
		fmt.Appendf(nil, "%s  node-v24.24.0-darwin-arm64.tar.gz\n", sha256Hex(nodeTar)))
	f.set(t, "https://npmmirror.example.test/node/v24.24.0/node-v24.24.0-darwin-arm64.tar.gz", nodeTar)

	bunProxiedBase := "https://proxy.example.test/cache/" + OfficialBunSource + "/bun-v1.1.30/"
	f.set(t, bunProxiedBase+"SHASUMS256.txt", fmt.Appendf(nil, "%s  bun-darwin-aarch64.zip\n", sha256Hex(bunZip)))
	f.set(t, bunProxiedBase+"bun-darwin-aarch64.zip", bunZip)

	ins := NewInstaller(Sources{
		Default: "https://proxy.example.test/cache",
		Go:      "official",
		Node:    "https://npmmirror.example.test/node",
	}, nil)

	root := t.TempDir()
	for _, tc := range []struct {
		ref        Ref
		wantSource string
	}{
		{Ref{Name: "go", Version: "1.27.3", Platform: "darwin/arm64", Digest: cas.Digest(goTar)}, OfficialGoSource},
		{Ref{Name: "node", Version: "24.24.0", Platform: "darwin/arm64", Digest: cas.Digest(nodeTar)}, "https://npmmirror.example.test/node"},
		{Ref{Name: "bun", Version: "1.1.30", Platform: "darwin/arm64", Digest: cas.Digest(bunZip)}, "https://proxy.example.test/cache/" + OfficialBunSource},
	} {
		in, err := ins.Install(context.Background(), root, tc.ref)
		if err != nil {
			t.Fatalf("安装 %s 失败：%v", tc.ref.Name, err)
		}
		if in.Source != tc.wantSource {
			t.Errorf("%s Source = %q，期望 %q", tc.ref.Name, in.Source, tc.wantSource)
		}
	}
}

func TestInstaller_AuthIsolationAndRedaction(t *testing.T) {
	t.Parallel()
	nodeTar := tarGzBytes(t, []tarEntry{
		{name: "node-v24.24.0-darwin-arm64/bin/node", typ: tar.TypeReg, mode: 0o755, body: "node"},
	})

	var (
		mu      sync.Mutex
		cdnAuth string
	)
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		cdnAuth = r.Header.Get("Authorization")
		mu.Unlock()
		_, _ = w.Write(nodeTar)
	}))
	t.Cleanup(cdn.Close)

	authB64 := base64.StdEncoding.EncodeToString([]byte("deploy:s3cr3t-mirror-pw"))
	wantAuth := "Basic " + authB64
	var mirrorSawAuth bool
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != wantAuth {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mirrorSawAuth = true
		switch r.URL.Path {
		case "/node/v24.24.0/SHASUMS256.txt":
			_, _ = fmt.Fprintf(w, "%s  node-v24.24.0-darwin-arm64.tar.gz\n", sha256Hex(nodeTar))
		case "/node/v24.24.0/node-v24.24.0-darwin-arm64.tar.gz":
			http.Redirect(w, r, cdn.URL+"/node-v24.24.0-darwin-arm64.tar.gz", http.StatusFound)
		default:
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	t.Cleanup(mirror.Close)

	withCreds := strings.Replace(mirror.URL, "http://", "http://deploy:s3cr3t-mirror-pw@", 1) + "/node"
	ins := NewInstaller(Sources{Node: withCreds}, &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "echo-secret") {
				return nil, fmt.Errorf("upstream rejected s3cr3t-mirror-pw and %s", authB64)
			}
			return mirror.Client().Transport.RoundTrip(req)
		}),
	})

	t.Run("同源携带认证且跨主机重定向剥离", func(t *testing.T) {
		in, err := ins.Install(context.Background(), t.TempDir(), Ref{
			Name: "node", Version: "24.24.0", Platform: "darwin/arm64", Digest: cas.Digest(nodeTar),
		})
		if err != nil {
			t.Fatalf("Install = %v", err)
		}
		if !mirrorSawAuth {
			t.Error("镜像源未收到 Basic 认证头")
		}
		mu.Lock()
		gotCDNAuth := cdnAuth
		mu.Unlock()
		if gotCDNAuth != "" {
			t.Errorf("跨主机重定向泄露了 Authorization 头：%q", gotCDNAuth)
		}
		summary := InstallSummary(in.Reused, in.Source, in.Fallback, 50*time.Millisecond)
		if strings.Contains(summary, "s3cr3t-mirror-pw") || strings.Contains(summary, "deploy") || !strings.Contains(summary, "http://***@") {
			t.Errorf("日志未隐藏凭据：%q", summary)
		}
	})

	t.Run("底层错误回显密码和Base64时全部脱敏", func(t *testing.T) {
		_, err := ins.Install(context.Background(), t.TempDir(), Ref{
			Name: "node", Version: "echo-secret", Platform: "darwin/arm64", Digest: cas.Digest(nodeTar),
		})
		if err == nil {
			t.Fatal("期望安装失败")
		}
		for _, secret := range []string{"s3cr3t-mirror-pw", "deploy:s3cr3t-mirror-pw", authB64} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("错误暴露了凭据 %q：%v", secret, err)
			}
		}
		if !strings.Contains(err.Error(), StageChecksum) {
			t.Errorf("错误未标明失败环节 %q：%v", StageChecksum, err)
		}
	})

	t.Run("带凭据源取消时保留context.Canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := ins.Install(ctx, t.TempDir(), Ref{
			Name: "node", Version: "24.24.0", Platform: "darwin/arm64", Digest: cas.Digest(nodeTar),
		})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Install = %v，期望 errors.Is(context.Canceled)", err)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestInstaller_SHA256VerificationAndRetry(t *testing.T) {
	f := newFakeUpstream(t)
	goodNodeTar := tarGzBytes(t, []tarEntry{
		{name: "node-v24.24.0-darwin-arm64/bin/node", typ: tar.TypeReg, mode: 0o755, body: "good-node"},
	})
	tamperedNodeTar := tarGzBytes(t, []tarEntry{
		{name: "node-v24.24.0-darwin-arm64/bin/node", typ: tar.TypeReg, mode: 0o755, body: "tampered-node"},
	})
	goodGoTar := goTarball(t, "1.27.3")

	f.set(t, "https://nodejs.org/dist/v24.24.0/SHASUMS256.txt",
		fmt.Appendf(nil, "%s  node-v24.24.0-darwin-arm64.tar.gz\n", sha256Hex(goodNodeTar)))
	f.set(t, "https://nodejs.org/dist/v24.24.0/node-v24.24.0-darwin-arm64.tar.gz", goodNodeTar)

	ins := NewInstaller(Sources{
		Go:                 "https://gomirror.example.test/dl",
		Node:               "https://mirror.example.test/node",
		FallbackToOfficial: true,
	}, nil)

	t.Run("Node清单与包体篡改不回退且修复后可重试", func(t *testing.T) {
		root := t.TempDir()
		ref := Ref{Name: "node", Version: "24.24.0", Platform: "darwin/arm64", Digest: cas.Digest(goodNodeTar)}

		f.set(t, "https://mirror.example.test/node/v24.24.0/SHASUMS256.txt",
			fmt.Appendf(nil, "%s  node-v24.24.0-darwin-arm64.tar.gz\n", sha256Hex(tamperedNodeTar)))
		f.set(t, "https://mirror.example.test/node/v24.24.0/node-v24.24.0-darwin-arm64.tar.gz", tamperedNodeTar)

		if _, err := ins.Install(context.Background(), root, ref); err == nil || !strings.Contains(err.Error(), StageVerify) {
			t.Fatalf("清单摘要不匹配应报 %s：%v", StageVerify, err)
		}
		if n := f.hitCount(t, "https://nodejs.org/dist/v24.24.0/SHASUMS256.txt"); n != 0 {
			t.Errorf("校验摘要失败不应回退官方源，实际请求官方源 %d 次", n)
		}

		f.set(t, "https://mirror.example.test/node/v24.24.0/SHASUMS256.txt",
			fmt.Appendf(nil, "%s  node-v24.24.0-darwin-arm64.tar.gz\n", sha256Hex(goodNodeTar)))
		if _, err := ins.Install(context.Background(), root, ref); err == nil || !strings.Contains(err.Error(), StageVerify) {
			t.Fatalf("包体摘要不匹配应报 %s：%v", StageVerify, err)
		}
		if n := f.hitCount(t, "https://nodejs.org/dist/v24.24.0/SHASUMS256.txt"); n != 0 {
			t.Errorf("包体摘要不匹配不应回退官方源，实际请求官方源 %d 次", n)
		}
		assertNoTemp(t, root)

		f.set(t, "https://mirror.example.test/node/v24.24.0/node-v24.24.0-darwin-arm64.tar.gz", goodNodeTar)
		in, err := ins.Install(context.Background(), root, ref)
		if err != nil {
			t.Fatalf("修复镜像后重试安装失败：%v", err)
		}
		assertInstalled(t, in.Dir, installed{path: "bin/node", content: "good-node", exec: true})
	})

	t.Run("Go镜像索引摘要损坏时失效缓存并可在修复后重试", func(t *testing.T) {
		root := t.TempDir()
		ref := Ref{Name: "go", Version: "1.27.3", Platform: "darwin/arm64", Digest: cas.Digest(goodGoTar)}
		f.set(t, "https://gomirror.example.test/dl/go1.27.3.darwin-arm64.tar.gz", goodGoTar)
		f.setJSON(t, "https://gomirror.example.test/dl/", []map[string]any{{
			"version": "go1.27.3", "stable": true,
			"files": []map[string]any{{"filename": "go1.27.3.darwin-arm64.tar.gz", "os": "darwin", "arch": "arm64", "kind": "archive", "sha256": sha256Hex([]byte("wrong"))}},
		}})

		if _, err := ins.Install(context.Background(), root, ref); err == nil || !strings.Contains(err.Error(), StageVerify) {
			t.Fatalf("Go 索引摘要错误应报 %s：%v", StageVerify, err)
		}

		f.setJSON(t, "https://gomirror.example.test/dl/", []map[string]any{{
			"version": "go1.27.3", "stable": true,
			"files": []map[string]any{{"filename": "go1.27.3.darwin-arm64.tar.gz", "os": "darwin", "arch": "arm64", "kind": "archive", "sha256": sha256Hex(goodGoTar)}},
		}})
		in, err := ins.Install(context.Background(), root, ref)
		if err != nil {
			t.Fatalf("Go 镜像修复索引后重试失败：%v", err)
		}
		assertInstalled(t, in.Dir, installed{path: "VERSION", content: "go1.27.3"})
	})
}

func TestInstaller_ReuseAcrossSourceSwitch(t *testing.T) {
	f := newFakeUpstream(t)
	nodeTar := tarGzBytes(t, []tarEntry{
		{name: "node-v24.24.0-darwin-arm64/bin/node", typ: tar.TypeReg, mode: 0o755, body: "node24"},
	})
	ref := Ref{Name: "node", Version: "24.24.0", Platform: "darwin/arm64", Digest: cas.Digest(nodeTar)}

	f.set(t, "https://mirror-a.example.test/node/v24.24.0/SHASUMS256.txt",
		fmt.Appendf(nil, "%s  node-v24.24.0-darwin-arm64.tar.gz\n", sha256Hex(nodeTar)))
	f.set(t, "https://mirror-a.example.test/node/v24.24.0/node-v24.24.0-darwin-arm64.tar.gz", nodeTar)

	root := t.TempDir()
	insA := NewInstaller(Sources{Node: "https://mirror-a.example.test/node"}, nil)
	first, err := insA.Install(context.Background(), root, ref)
	if err != nil || first.Reused {
		t.Fatalf("首次安装 = %+v, %v", first, err)
	}

	insB := NewInstaller(Sources{Node: "https://mirror-b.example.test/node"}, nil)
	second, err := insB.Install(context.Background(), root, ref)
	if err != nil {
		t.Fatalf("切换下载源后复用失败：%v", err)
	}
	if !second.Reused || second.Dir != first.Dir {
		t.Errorf("切换下载源后 = %+v，期望复用 %s", second, first.Dir)
	}
	if got := InstallSummary(second.Reused, second.Source, second.Fallback, time.Millisecond); got != "已安装，直接使用" {
		t.Errorf("复用日志 = %q", got)
	}
	if n := f.hitCount(t, "https://mirror-b.example.test/node/v24.24.0/SHASUMS256.txt"); n != 0 {
		t.Errorf("本地复用时不应访问新镜像源，实际访问 %d 次", n)
	}
}

func TestInstaller_FallbackToOfficial(t *testing.T) {
	f := newFakeUpstream(t)
	nodeTar := tarGzBytes(t, []tarEntry{
		{name: "node-v24.24.0-darwin-arm64/bin/node", typ: tar.TypeReg, mode: 0o755, body: "official-node"},
	})
	ref := Ref{Name: "node", Version: "24.24.0", Platform: "darwin/arm64", Digest: cas.Digest(nodeTar)}

	f.set(t, "https://nodejs.org/dist/v24.24.0/SHASUMS256.txt",
		fmt.Appendf(nil, "%s  node-v24.24.0-darwin-arm64.tar.gz\n", sha256Hex(nodeTar)))
	f.set(t, "https://nodejs.org/dist/v24.24.0/node-v24.24.0-darwin-arm64.tar.gz", nodeTar)

	t.Run("默认不回退", func(t *testing.T) {
		noFallback := NewInstaller(Sources{Node: "https://broken-mirror.example.test/node"}, nil)
		_, err := noFallback.Install(context.Background(), t.TempDir(), ref)
		if err == nil || !strings.Contains(err.Error(), "broken-mirror.example.test") || !strings.Contains(err.Error(), StageChecksum) {
			t.Fatalf("默认不回退应报错并指明镜像源与环节：%v", err)
		}
		if n := f.hitCount(t, "https://nodejs.org/dist/v24.24.0/SHASUMS256.txt"); n != 0 {
			t.Errorf("默认不回退却请求了官方源 %d 次", n)
		}
	})

	t.Run("开启回退后镜像失败转走官方源", func(t *testing.T) {
		withFallback := NewInstaller(Sources{
			Node:               "https://user:secretpw@broken-mirror.example.test/node",
			FallbackToOfficial: true,
		}, nil)
		in, err := withFallback.Install(context.Background(), t.TempDir(), ref)
		if err != nil {
			t.Fatalf("开启回退后安装失败：%v", err)
		}
		if in.Source != OfficialNodeSource || in.Fallback == nil {
			t.Fatalf("Installed = %+v，期望回退官方源并带 Fallback 说明", in)
		}
		logLine := InstallSummary(in.Reused, in.Source, in.Fallback, 100*time.Millisecond)
		if strings.Contains(logLine, "secretpw") {
			t.Errorf("回退日志暴露了密码：%s", logLine)
		}
		for _, want := range []string{"https://***@broken-mirror.example.test/node", StageChecksum, "已回退官方源 https://nodejs.org/dist"} {
			if !strings.Contains(logLine, want) {
				t.Errorf("回退日志 = %q，缺少 %q", logLine, want)
			}
		}
	})

	t.Run("取消时不回退官方源", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var officialHits int
		client := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host == "cancel-mirror.example.test" {
					cancel()
					return nil, errors.New("connection aborted")
				}
				officialHits++
				return nil, errors.New("unexpected fallback request")
			}),
		}
		ins := NewInstaller(Sources{
			Node:               "https://cancel-mirror.example.test/node",
			FallbackToOfficial: true,
		}, client)
		if _, err := ins.Install(ctx, t.TempDir(), ref); err == nil {
			t.Fatal("取消后期望安装失败")
		}
		if officialHits != 0 {
			t.Errorf("ctx 取消后不应回退官方源，实际请求官方源 %d 次", officialHits)
		}
	})
}

func TestSourceScopeRejectsHTTPSDowngradeRedirect(t *testing.T) {
	t.Parallel()
	var httpTargetHit bool
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Scheme == "https" {
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{"http://mirror.example.test/pkg.tar.gz"}},
					Body:       http.NoBody,
					Request:    req,
				}, nil
			}
			httpTargetHit = true
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
		}),
	}
	ins := NewInstaller(Sources{Node: "https://mirror.example.test/node"}, client)
	sc, err := ins.scopeFor(ins.sources.Resolve("node"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := sc.httpGet(context.Background(), "https://mirror.example.test/node/pkg.tar.gz")
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "拒绝从 https 重定向到 http") {
		t.Fatalf("应拒绝 https→http 降级重定向，实际 err=%v", err)
	}
	if httpTargetHit {
		t.Fatal("降级重定向被拒绝前不应请求明文 http 目标")
	}
}

func TestResolveNPMPackageTarballBoundary(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		raw       string
		cleanBase string
		want      string
		wantErr   string
	}{
		{
			name:      "https 源改写官方前缀",
			raw:       "https://registry.npmjs.org/pnpm/-/pnpm-9.12.0.tgz",
			cleanBase: "https://mirror.example.test/npm",
			want:      "https://mirror.example.test/npm/pnpm/-/pnpm-9.12.0.tgz",
		},
		{
			name:      "https 源允许同源 https tarball",
			raw:       "https://mirror.example.test/files/pnpm-9.12.0.tgz",
			cleanBase: "https://mirror.example.test/npm",
			want:      "https://mirror.example.test/files/pnpm-9.12.0.tgz",
		},
		{
			name:      "https 源拒绝明文 http tarball",
			raw:       "http://mirror.example.test/files/pnpm-9.12.0.tgz",
			cleanBase: "https://mirror.example.test/npm",
			wantErr:   "明文 http",
		},
		{
			name:      "https 源拒绝非同源 tarball",
			raw:       "https://evil.example.test/pnpm-9.12.0.tgz",
			cleanBase: "https://mirror.example.test/npm",
			wantErr:   "不同源",
		},
		{
			name:      "显式 http 内网源允许同源 http tarball（C6）",
			raw:       "http://10.0.0.5:4873/pnpm/-/pnpm-9.12.0.tgz",
			cleanBase: "http://10.0.0.5:4873",
			want:      "http://10.0.0.5:4873/pnpm/-/pnpm-9.12.0.tgz",
		},
		{
			name:      "显式 http 内网源拒绝跨主机 tarball",
			raw:       "http://169.254.169.254/latest/meta-data",
			cleanBase: "http://10.0.0.5:4873",
			wantErr:   "不同源",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveNPMPackageTarball(tc.raw, tc.cleanBase)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("期望错误包含 %q，实际 got=%q err=%v", tc.wantErr, got, err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got=%q err=%v，期望 %q", got, err, tc.want)
			}
		})
	}
}

func TestZeroValueInstallerNoPanic(t *testing.T) {
	t.Parallel()
	var ins Installer
	if c := ins.goIndexFor("https://go.dev/dl/?mode=json&include=all"); c == nil {
		t.Fatal("零值 Installer.goIndexFor 返回 nil")
	}
	if c := ins.nodeIndexFor("https://nodejs.org/dist/index.json"); c == nil {
		t.Fatal("零值 Installer.nodeIndexFor 返回 nil")
	}
	if c := ins.ghIndexFor("https://api.github.com/repos/x/y/releases"); c == nil {
		t.Fatal("零值 Installer.ghIndexFor 返回 nil")
	}
}
