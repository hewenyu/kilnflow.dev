package toolchain

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cas"
)

var testRustComponents = [5]string{
	"cargo",
	"clippy-preview",
	"rust-std",
	"rustc",
	"rustfmt-preview",
}

func expectedRustBundleDigest(hashes map[string]string) string {
	h := sha256.New()
	for _, comp := range testRustComponents {
		fmt.Fprintf(h, "%s=%s\n", comp, strings.ToLower(hashes[comp]))
	}
	return cas.DigestPrefix + hex.EncodeToString(h.Sum(nil))
}

type fakeRustRelease struct {
	version       string
	date          string
	triple        string
	manifestURL   string
	manifestTOML  string
	componentURLs map[string]string
	componentBody map[string][]byte
	digest        string
}

func makeFakeRustComponentTarball(t *testing.T, version, triple, comp string, extra []tarEntry) []byte {
	t.Helper()
	prefix := fmt.Sprintf("%s-%s-%s", comp, version, triple)
	compDir := comp
	if comp == "rust-std" {
		compDir = "rust-std-" + triple
	}
	entries := []tarEntry{
		{name: prefix + "/", typ: tar.TypeDir, mode: 0o755},
		{name: prefix + "/LICENSE-APACHE", typ: tar.TypeReg, body: "apache"},
		{name: prefix + "/install.sh", typ: tar.TypeReg, mode: 0o755, body: "#!/bin/sh\nexit 1\n"},
		{name: prefix + "/components", typ: tar.TypeReg, body: compDir + "\n"},
		{name: prefix + "/" + compDir + "/manifest.in", typ: tar.TypeReg, body: "file:bin/example\n"},
	}
	for _, e := range extra {
		e.name = prefix + "/" + compDir + "/" + e.name
		entries = append(entries, e)
	}
	return tarGzBytes(t, entries)
}

func registerFakeRust(t *testing.T, f *fakeUpstream, baseURL, manifestPath, pkgVersion, date, triple string, urlPrefix string) fakeRustRelease {
	t.Helper()
	if urlPrefix == "" {
		urlPrefix = OfficialRustSource
	}
	fileVer, _, _ := strings.Cut(pkgVersion, " ")
	compFiles := map[string][]tarEntry{
		"rustc": {
			{name: "bin/rustc", typ: tar.TypeReg, mode: 0o755, body: "#!/bin/sh\necho rustc-" + fileVer + "\n"},
			{name: "lib/librustc_driver.so", typ: tar.TypeReg, body: "driver-" + fileVer},
		},
		"cargo": {
			{name: "bin/cargo", typ: tar.TypeReg, mode: 0o755, body: "#!/bin/sh\necho cargo-" + fileVer + "\n"},
		},
		"rust-std": {
			{name: "lib/rustlib/" + triple + "/lib/libstd.rlib", typ: tar.TypeReg, body: "std-" + fileVer},
		},
		"clippy-preview": {
			{name: "bin/cargo-clippy", typ: tar.TypeReg, mode: 0o755, body: "#!/bin/sh\necho clippy-" + fileVer + "\n"},
		},
		"rustfmt-preview": {
			{name: "bin/rustfmt", typ: tar.TypeReg, mode: 0o755, body: "#!/bin/sh\necho rustfmt-" + fileVer + "\n"},
		},
	}

	compURLs := make(map[string]string, len(testRustComponents))
	compBodies := make(map[string][]byte, len(testRustComponents))
	hashes := make(map[string]string, len(testRustComponents))

	var manifest strings.Builder
	fmt.Fprintf(&manifest, "manifest-version = \"2\"\ndate = %q\n\n[pkg.rust]\nversion = %q\n", date, pkgVersion)
	for _, comp := range testRustComponents {
		tarName := strings.TrimSuffix(comp, "-preview")
		body := makeFakeRustComponentTarball(t, fileVer, triple, comp, compFiles[comp])
		h := sha256Hex(body)
		relPath := fmt.Sprintf("%s/%s-%s-%s.tar.gz", date, tarName, fileVer, triple)
		manifestURL := urlPrefix + "/" + relPath
		serveURL := strings.TrimRight(baseURL, "/") + "/" + relPath
		compURLs[comp] = serveURL
		compBodies[comp] = body
		hashes[comp] = h
		f.set(t, serveURL, body)
		fmt.Fprintf(&manifest, "\n[pkg.%q.target.%q]\navailable = true\nurl = %q\nhash = %q\n", comp, triple, manifestURL, h)
	}

	mURL := strings.TrimRight(baseURL, "/") + "/" + manifestPath
	mText := manifest.String()
	f.set(t, mURL, []byte(mText))

	return fakeRustRelease{
		version:       fileVer,
		date:          date,
		triple:        triple,
		manifestURL:   mURL,
		manifestTOML:  mText,
		componentURLs: compURLs,
		componentBody: compBodies,
		digest:        expectedRustBundleDigest(hashes),
	}
}

func TestDefaultMaxSize(t *testing.T) {
	t.Parallel()
	if DefaultMaxSize != 10<<30 {
		t.Errorf("DefaultMaxSize = %d，期望 10Gi（%d）", DefaultMaxSize, int64(10<<30))
	}
}

func TestRustTarget(t *testing.T) {
	t.Parallel()
	cases := []struct {
		platform string
		want     string
		wantErr  bool
	}{
		{"darwin/arm64", "aarch64-apple-darwin", false},
		{"darwin/amd64", "x86_64-apple-darwin", false},
		{"linux/amd64", "x86_64-unknown-linux-gnu", false},
		{"linux/arm64", "aarch64-unknown-linux-gnu", false},
		{"linux/arm64/gnu", "aarch64-unknown-linux-gnu", false},
		{"linux/amd64/musl", "x86_64-unknown-linux-gnu", false},
		{"windows/amd64", "", true},
		{"linux/riscv64", "", true},
		{"linux", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.platform, func(t *testing.T) {
			t.Parallel()
			got, err := rustTarget(tc.platform)
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Errorf("rustTarget(%q) = %q, %v，期望 %q, wantErr=%v", tc.platform, got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestParseRustSpec(t *testing.T) {
	t.Parallel()
	valid := []struct {
		spec     string
		wantPath string
		wantKind rustSpecKind
	}{
		{"1.85.0", "channel-rust-1.85.0.toml", rustSpecExact},
		{" 1.85 ", "channel-rust-1.85.toml", rustSpecMinor},
		{"stable", "channel-rust-stable.toml", rustSpecStable},
		{"beta", "channel-rust-beta.toml", rustSpecChannel},
		{"nightly", "channel-rust-nightly.toml", rustSpecChannel},
		{"stable-2025-01-09", "2025-01-09/channel-rust-stable.toml", rustSpecStable},
		{"beta-2025-02-17", "2025-02-17/channel-rust-beta.toml", rustSpecPinnedChannel},
		{"nightly-2025-02-17", "2025-02-17/channel-rust-nightly.toml", rustSpecPinnedChannel},
	}
	for _, tc := range valid {
		t.Run(tc.spec, func(t *testing.T) {
			t.Parallel()
			got, err := parseRustSpec(tc.spec)
			if err != nil {
				t.Fatalf("parseRustSpec(%q) = %v", tc.spec, err)
			}
			if got.manifestPath != tc.wantPath || got.kind != tc.wantKind {
				t.Errorf("parseRustSpec(%q) = %+v，期望 path=%q kind=%v", tc.spec, got, tc.wantPath, tc.wantKind)
			}
		})
	}

	invalid := []struct {
		name string
		spec string
		want string
	}{
		{"空串", "  ", "空的 Rust 版本声明"},
		{"路径穿越", "../1.85.0", "无效"},
		{"斜杠", "2025-01-09/stable", "无效"},
		{"查询参数", "1.85.0?x=1", "无效"},
		{"非法日期", "nightly-2025-02-30", "无法解析"},
		{"附带目标三元组", "1.85.0-aarch64-apple-darwin", "目标三元组"},
		{"未知通道", "canary", "无法解析"},
		{"四段版本", "1.85.0.1", "无法解析"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := parseRustSpec(tc.spec); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("parseRustSpec(%q) = %v，期望包含 %q", tc.spec, err, tc.want)
			}
		})
	}
}

func TestRustManifestPathForLocked(t *testing.T) {
	t.Parallel()
	for ver, want := range map[string]string{
		"1.85.0":             "channel-rust-1.85.0.toml",
		"beta-2025-02-17":    "2025-02-17/channel-rust-beta.toml",
		"nightly-2025-02-17": "2025-02-17/channel-rust-nightly.toml",
	} {
		if got, err := rustManifestPathForLocked(ver); err != nil || got != want {
			t.Errorf("rustManifestPathForLocked(%q) = %q, %v，期望 %q", ver, got, err, want)
		}
	}
	for _, bad := range []string{"", "1.85", "stable", "nightly", "beta-2025-02-30", "../1.85.0"} {
		if _, err := rustManifestPathForLocked(bad); err == nil {
			t.Errorf("rustManifestPathForLocked(%q) 期望失败", bad)
		}
	}
}

func TestResolveRustPackageURL(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		raw       string
		cleanBase string
		want      string
		wantErr   bool
	}{
		{
			name:      "官方源原样保留",
			raw:       "https://static.rust-lang.org/dist/2025-01-09/rustc-1.84.0-aarch64-apple-darwin.tar.gz",
			cleanBase: OfficialRustSource,
			want:      "https://static.rust-lang.org/dist/2025-01-09/rustc-1.84.0-aarch64-apple-darwin.tar.gz",
		},
		{
			name:      "镜像源自动改写官方前缀",
			raw:       "https://static.rust-lang.org/dist/2025-01-09/rustc-1.84.0-aarch64-apple-darwin.tar.gz",
			cleanBase: "https://mirrors.ustc.edu.cn/rust-static/dist",
			want:      "https://mirrors.ustc.edu.cn/rust-static/dist/2025-01-09/rustc-1.84.0-aarch64-apple-darwin.tar.gz",
		},
		{
			name:      "清单已改写为当前生效源前缀允许通过",
			raw:       "https://mirrors.ustc.edu.cn/rust-static/dist/2025-01-09/rustc-1.84.0-aarch64-apple-darwin.tar.gz",
			cleanBase: "https://mirrors.ustc.edu.cn/rust-static/dist",
			want:      "https://mirrors.ustc.edu.cn/rust-static/dist/2025-01-09/rustc-1.84.0-aarch64-apple-darwin.tar.gz",
		},
		{
			name:      "相对 dist 路径拼到生效源",
			raw:       "dist/2025-01-09/cargo-1.84.0-aarch64-apple-darwin.tar.gz",
			cleanBase: "https://mirrors.tuna.tsinghua.edu.cn/rustup/dist",
			want:      "https://mirrors.tuna.tsinghua.edu.cn/rustup/dist/2025-01-09/cargo-1.84.0-aarch64-apple-darwin.tar.gz",
		},
		{name: "拒绝清单指向任意第三方外域", raw: "https://media.example.test/dist/2025-01-09/rustc-1.84.0-aarch64-apple-darwin.tar.gz", cleanBase: "https://mirror.example.test/dist", wantErr: true},
		{name: "拒绝同域但越出目录边界的前缀", raw: "https://mirror.example.test/dist-other/2025-01-09/rustc-1.84.0-aarch64-apple-darwin.tar.gz", cleanBase: "https://mirror.example.test/dist", wantErr: true},
		{name: "空地址", raw: "", cleanBase: OfficialRustSource, wantErr: true},
		{name: "非 tar.gz", raw: "https://static.rust-lang.org/dist/2025-01-09/rustc.tar.xz", cleanBase: OfficialRustSource, wantErr: true},
		{name: "路径穿越", raw: "https://static.rust-lang.org/dist/../secret.tar.gz", cleanBase: OfficialRustSource, wantErr: true},
		{name: "编码路径穿越", raw: "https://static.rust-lang.org/dist/2025-01-09/%2e%2e/secret.tar.gz", cleanBase: OfficialRustSource, wantErr: true},
		{name: "带查询参数拒绝", raw: "https://static.rust-lang.org/dist/2025-01-09/rustc.tar.gz?sig=1", cleanBase: OfficialRustSource, wantErr: true},
		{name: "非法 scheme", raw: "file:///tmp/rustc.tar.gz", cleanBase: OfficialRustSource, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := resolveRustPackageURL(tc.raw, tc.cleanBase)
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Errorf("resolveRustPackageURL(%q, %q) = %q, %v，期望 %q, wantErr=%v", tc.raw, tc.cleanBase, got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestRustBundleDigest(t *testing.T) {
	t.Parallel()
	// 独立预计算的规范摘要向量（五组件按名称升序每行 "<组件>=<64位小写hex>\n"）
	const wantFixedDigest = "6a732d053fca34ec38e495fb03f90003e3365ce87af49d4790122f9b29a1625f"

	base := map[string]string{
		"cargo":           strings.Repeat("a", 64),
		"clippy-preview":  strings.Repeat("b", 64),
		"rust-std":        strings.Repeat("c", 64),
		"rustc":           strings.Repeat("d", 64),
		"rustfmt-preview": strings.Repeat("e", 64),
	}
	upper := map[string]string{
		"cargo":           strings.Repeat("A", 64),
		"clippy-preview":  strings.Repeat("B", 64),
		"rust-std":        strings.Repeat("C", 64),
		"rustc":           strings.Repeat("D", 64),
		"rustfmt-preview": strings.Repeat("E", 64),
	}
	d1 := rustBundleDigest(base)
	d2 := rustBundleDigest(upper)
	if d1 != wantFixedDigest || d2 != wantFixedDigest {
		t.Fatalf("组合摘要不匹配规范向量：d1=%s d2=%s，期望 %s", d1, d2, wantFixedDigest)
	}
	for _, comp := range testRustComponents {
		mutated := maps.Clone(base)
		mutated[comp] = strings.Repeat("f", 64)
		if got := rustBundleDigest(mutated); got == wantFixedDigest {
			t.Errorf("修改组件 %s 的摘要后组合摘要未变化", comp)
		}
	}
}

func TestRustGenerateAndSources(t *testing.T) {
	f := newFakeUpstream(t)
	relStable := registerFakeRust(t, f, OfficialRustSource, "channel-rust-1.85.1.toml", "1.85.1 (abc 2025-02-17)", "2025-02-17", "aarch64-apple-darwin", OfficialRustSource)
	f.set(t, OfficialRustSource+"/channel-rust-1.85.toml", []byte(relStable.manifestTOML))
	f.set(t, OfficialRustSource+"/channel-rust-stable.toml", []byte(relStable.manifestTOML))

	relNightly := registerFakeRust(t, f, OfficialRustSource, "2025-02-17/channel-rust-nightly.toml", "1.87.0-nightly (def 2025-02-16)", "2025-02-17", "aarch64-apple-darwin", OfficialRustSource)
	f.set(t, OfficialRustSource+"/channel-rust-nightly.toml", []byte(relNightly.manifestTOML))

	relBeta := registerFakeRust(t, f, OfficialRustSource, "2025-02-17/channel-rust-beta.toml", "1.86.0-beta.2 (ghi 2025-02-16)", "2025-02-17", "aarch64-apple-darwin", OfficialRustSource)
	f.set(t, OfficialRustSource+"/channel-rust-beta.toml", []byte(relBeta.manifestTOML))
	f.set(t, OfficialRustSource+"/2025-02-17/channel-rust-stable.toml", []byte(relStable.manifestTOML))

	cases := []struct {
		name    string
		files   map[string]string
		wantVer string
		wantDig string
	}{
		{
			name:    "rust-toolchain.toml 精确版",
			files:   map[string]string{"rust-toolchain.toml": "[toolchain]\nchannel = \"1.85.1\"\n"},
			wantVer: "1.85.1",
			wantDig: relStable.digest,
		},
		{
			name:    "rust-toolchain.toml 次版本解析到最新 patch",
			files:   map[string]string{"rust-toolchain.toml": "[toolchain]\nchannel = \"1.85\"\n"},
			wantVer: "1.85.1",
			wantDig: relStable.digest,
		},
		{
			name:    "rust-toolchain 纯文本 stable 解析为精确版本",
			files:   map[string]string{"rust-toolchain": "stable\n"},
			wantVer: "1.85.1",
			wantDig: relStable.digest,
		},
		{
			name:    "rust-toolchain 固定日期 stable 解析为精确版本",
			files:   map[string]string{"rust-toolchain": "stable-2025-02-17\n"},
			wantVer: "1.85.1",
			wantDig: relStable.digest,
		},
		{
			name:    "rust-toolchain 浮动 beta 固定到日期",
			files:   map[string]string{"rust-toolchain": "beta\n"},
			wantVer: "beta-2025-02-17",
			wantDig: relBeta.digest,
		},
		{
			name:    "rust-toolchain 固定日期 beta",
			files:   map[string]string{"rust-toolchain": "beta-2025-02-17\n"},
			wantVer: "beta-2025-02-17",
			wantDig: relBeta.digest,
		},
		{
			name:    "rust-toolchain 浮动 nightly 固定到日期",
			files:   map[string]string{"rust-toolchain": "nightly\n"},
			wantVer: "nightly-2025-02-17",
			wantDig: relNightly.digest,
		},
		{
			name:    "Cargo.toml workspace.package.rust-version 回退",
			files:   map[string]string{"Cargo.toml": "[package]\nname = \"app\"\nrust-version.workspace = true\n\n[workspace.package]\nrust-version = \"1.85\"\n"},
			wantVer: "1.85.1",
			wantDig: relStable.digest,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lock, err := Generate(context.Background(), writeRepo(t, tc.files), map[string][]string{"rust": {"darwin/arm64"}}, nil, discardf)
			if err != nil {
				t.Fatalf("Generate = %v", err)
			}
			assertLock(t, lock, map[string]*LockEntry{
				"rust": {Name: "rust", Version: tc.wantVer, Platforms: map[string]string{"darwin/arm64": tc.wantDig}},
			})
		})
	}

	// Generate 只读清单，绝不下载 5 个组件包体
	for _, rel := range []fakeRustRelease{relStable, relBeta, relNightly} {
		for comp, u := range rel.componentURLs {
			if n := f.hitCount(t, u); n != 0 {
				t.Errorf("Generate 不应下载组件 %s（%s），实际下载 %d 次", comp, u, n)
			}
		}
	}

	t.Run("通过镜像源生成与官方源一致的 lockfile", func(t *testing.T) {
		f2 := newFakeUpstream(t)
		mirrorBase := "https://rust-mirror.example.test/dist"
		relMirror := registerFakeRust(t, f2, mirrorBase, "channel-rust-1.85.1.toml", "1.85.1 (abc 2025-02-17)", "2025-02-17", "aarch64-apple-darwin", OfficialRustSource)
		f2.set(t, mirrorBase+"/channel-rust-1.85.toml", []byte(relMirror.manifestTOML))

		ins := NewInstaller(Sources{Rust: mirrorBase}, nil)
		repo := writeRepo(t, map[string]string{"rust-toolchain.toml": "[toolchain]\nchannel = \"1.85\"\n"})
		lock, err := ins.Generate(context.Background(), repo, map[string][]string{"rust": {"darwin/arm64"}}, nil, discardf)
		if err != nil {
			t.Fatalf("mirror Generate = %v", err)
		}
		assertLock(t, lock, map[string]*LockEntry{
			"rust": {Name: "rust", Version: "1.85.1", Platforms: map[string]string{"darwin/arm64": relMirror.digest}},
		})
		if n := f2.hitCount(t, OfficialRustSource+"/channel-rust-1.85.toml"); n != 0 {
			t.Errorf("配置镜像后不应请求官方源，实际 %d 次", n)
		}
	})
}

func TestRustInstallMultiVersionReuseAndConcurrent(t *testing.T) {
	f := newFakeUpstream(t)
	relStable := registerFakeRust(t, f, OfficialRustSource, "channel-rust-1.85.1.toml", "1.85.1 (abc 2025-02-17)", "2025-02-17", "aarch64-apple-darwin", OfficialRustSource)
	relNightly := registerFakeRust(t, f, OfficialRustSource, "2025-02-17/channel-rust-nightly.toml", "1.87.0-nightly (def 2025-02-16)", "2025-02-17", "aarch64-apple-darwin", OfficialRustSource)

	root := t.TempDir()
	refStable := Ref{Name: "rust", Version: "1.85.1", Platform: "darwin/arm64", Digest: relStable.digest}
	refNightly := Ref{Name: "rust", Version: "nightly-2025-02-17", Platform: "darwin/arm64", Digest: relNightly.digest}

	// 并发安装稳定版：每个组件只下载一次
	arrived, release := f.holdRequests(t, relStable.componentURLs["rustc"])
	const workers = 6
	results := make([]*Installed, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			results[i], errs[i] = Install(context.Background(), root, refStable)
		})
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-arrived:
		release()
		<-done
	case <-done:
		release()
	}

	for i := range workers {
		if errs[i] != nil || results[i].Dir != results[0].Dir {
			t.Fatalf("并发安装第 %d 项 = %+v, %v", i, results[i], errs[i])
		}
	}
	for comp, u := range relStable.componentURLs {
		if n := f.hitCount(t, u); n != 1 {
			t.Errorf("组件 %s 被下载 %d 次，期望 1 次", comp, n)
		}
	}

	// 同目录安装另一个版本（nightly）：独立目录互不干扰
	inNightly, err := Install(context.Background(), root, refNightly)
	if err != nil {
		t.Fatalf("安装 nightly 失败：%v", err)
	}
	if inNightly.Dir == results[0].Dir {
		t.Fatalf("不同版本应存放在独立目录：%s", inNightly.Dir)
	}

	// 校验两个版本的全部核心组件均合并到位且无顶层残留文件
	for _, tc := range []struct {
		dir, ver string
	}{
		{results[0].Dir, "1.85.1"},
		{inNightly.Dir, "1.87.0-nightly"},
	} {
		for _, want := range []installed{
			{path: "bin/rustc", content: "#!/bin/sh\necho rustc-" + tc.ver + "\n", exec: true},
			{path: "bin/cargo", content: "#!/bin/sh\necho cargo-" + tc.ver + "\n", exec: true},
			{path: "bin/cargo-clippy", content: "#!/bin/sh\necho clippy-" + tc.ver + "\n", exec: true},
			{path: "bin/rustfmt", content: "#!/bin/sh\necho rustfmt-" + tc.ver + "\n", exec: true},
			{path: "lib/librustc_driver.so", content: "driver-" + tc.ver},
			{path: "lib/rustlib/aarch64-apple-darwin/lib/libstd.rlib", content: "std-" + tc.ver},
		} {
			assertInstalled(t, tc.dir, want)
		}
		for _, unwanted := range []string{"manifest.in", "install.sh", "LICENSE-APACHE", "components"} {
			if _, err := os.Stat(filepath.Join(tc.dir, unwanted)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s 不应出现在安装目录中：%v", unwanted, err)
			}
		}
	}

	// ApplyEnv 仅前置 bin 到 PATH，不设 RUSTUP_HOME
	env := map[string]string{"PATH": "/usr/bin"}
	if err := ApplyEnv(env, []Mounted{{Mount: "/opt/kiln/rt/rust", Meta: results[0].Meta}}); err != nil {
		t.Fatal(err)
	}
	if env["PATH"] != "/opt/kiln/rt/rust/bin:/usr/bin" {
		t.Errorf("PATH = %q", env["PATH"])
	}
	if _, set := env["RUSTUP_HOME"]; set {
		t.Errorf("不应设置 RUSTUP_HOME：%v", env)
	}

	// 再次安装命中缓存不请求网络
	reused, err := Install(context.Background(), root, refStable)
	if err != nil || !reused.Reused || reused.Dir != results[0].Dir {
		t.Fatalf("再次安装 = %+v, %v，期望复用", reused, err)
	}
	if n := f.hitCount(t, relStable.manifestURL); n != 1 {
		t.Errorf("复用时不应再次请求清单（实际 %d 次）", n)
	}
	assertNoTemp(t, root)
}

func TestRustMirrorColdInstallTamperAndFallback(t *testing.T) {
	t.Run("官方源不可达时全程走镜像且改写官方前缀", func(t *testing.T) {
		f := newFakeUpstream(t)
		mirrorBase := "https://mirrors.ustc.edu.cn/rust-static/dist"
		rel := registerFakeRust(t, f, mirrorBase, "channel-rust-1.85.1.toml", "1.85.1 (abc 2025-02-17)", "2025-02-17", "x86_64-unknown-linux-gnu", OfficialRustSource)

		ins := NewInstaller(Sources{Rust: mirrorBase}, nil)
		in, err := ins.Install(context.Background(), t.TempDir(), Ref{
			Name: "rust", Version: "1.85.1", Platform: "linux/amd64", Digest: rel.digest,
		})
		if err != nil {
			t.Fatalf("镜像冷安装失败：%v", err)
		}
		if in.Source != mirrorBase || in.Reused {
			t.Errorf("Installed = %+v", in)
		}
		f.mu.Lock()
		hits := f.hits
		f.mu.Unlock()
		for hostPath := range hits {
			if strings.HasPrefix(hostPath, "static.rust-lang.org/") {
				t.Errorf("配置镜像后仍访问了官方源：%s", hostPath)
			}
		}
	})

	t.Run("通用代理前缀与单项切回官方源", func(t *testing.T) {
		f := newFakeUpstream(t)
		proxyBase := "https://proxy.example.test/cache/" + OfficialRustSource
		relProxy := registerFakeRust(t, f, proxyBase, "channel-rust-1.85.1.toml", "1.85.1 (abc 2025-02-17)", "2025-02-17", "aarch64-unknown-linux-gnu", OfficialRustSource)
		insProxy := NewInstaller(Sources{Default: "https://proxy.example.test/cache"}, nil)
		in, err := insProxy.Install(context.Background(), t.TempDir(), Ref{
			Name: "rust", Version: "1.85.1", Platform: "linux/arm64", Digest: relProxy.digest,
		})
		if err != nil || in.Source != proxyBase {
			t.Fatalf("默认代理安装 = %+v, %v", in, err)
		}

		relOff := registerFakeRust(t, f, OfficialRustSource, "channel-rust-1.85.1.toml", "1.85.1 (abc 2025-02-17)", "2025-02-17", "aarch64-unknown-linux-gnu", OfficialRustSource)
		insOff := NewInstaller(Sources{Default: "https://proxy.example.test/cache", Rust: SourceOfficial}, nil)
		inOff, err := insOff.Install(context.Background(), t.TempDir(), Ref{
			Name: "rust", Version: "1.85.1", Platform: "linux/arm64", Digest: relOff.digest,
		})
		if err != nil || inOff.Source != OfficialRustSource {
			t.Fatalf("单项 official 安装 = %+v, %v", inOff, err)
		}
	})
}

func TestRustMirrorTamperAndBoundaryReject(t *testing.T) {
	t.Run("清单篡改或任意组件包体篡改绝不回退官方源且修复后可重试", func(t *testing.T) {
		f := newFakeUpstream(t)
		mirrorBase := "https://rust-mirror.example.test/dist"
		relOff := registerFakeRust(t, f, OfficialRustSource, "channel-rust-1.85.1.toml", "1.85.1 (abc 2025-02-17)", "2025-02-17", "aarch64-apple-darwin", OfficialRustSource)
		relMir := registerFakeRust(t, f, mirrorBase, "channel-rust-1.85.1.toml", "1.85.1 (abc 2025-02-17)", "2025-02-17", "aarch64-apple-darwin", OfficialRustSource)

		ins := NewInstaller(Sources{Rust: mirrorBase, FallbackToOfficial: true}, nil)
		ref := Ref{Name: "rust", Version: "1.85.1", Platform: "darwin/arm64", Digest: relMir.digest}
		root := t.TempDir()

		// 1. 篡改清单里某个组件的 hash：组合摘要不匹配，不下载任何归档且绝不回退官方源
		tamperedManifest := strings.Replace(relMir.manifestTOML, sha256Hex(relMir.componentBody["cargo"]), strings.Repeat("0", 64), 1)
		f.set(t, relMir.manifestURL, []byte(tamperedManifest))
		if _, err := ins.Install(context.Background(), root, ref); err == nil || !strings.Contains(err.Error(), StageVerify) {
			t.Fatalf("清单篡改应报 %s：%v", StageVerify, err)
		}
		for comp, u := range relMir.componentURLs {
			if n := f.hitCount(t, u); n != 0 {
				t.Errorf("清单摘要不匹配应在下载前拦截，组件 %s 却被请求 %d 次", comp, n)
			}
		}
		if n := f.hitCount(t, relOff.manifestURL); n != 0 {
			t.Errorf("清单摘要不匹配不应回退官方源，实际请求 %d 次", n)
		}

		// 2. 恢复清单，篡改第 3 个组件（rust-std）包体：流式校验失败，绝不回退官方源且不留残留
		f.set(t, relMir.manifestURL, []byte(relMir.manifestTOML))
		f.set(t, relMir.componentURLs["rust-std"], []byte("corrupted-tarball"))
		if _, err := ins.Install(context.Background(), root, ref); err == nil || !strings.Contains(err.Error(), StageVerify) {
			t.Fatalf("组件包体篡改应报 %s：%v", StageVerify, err)
		}
		if n := f.hitCount(t, relOff.manifestURL); n != 0 {
			t.Errorf("组件包体校验失败不应回退官方源，实际请求 %d 次", n)
		}
		assertNoTemp(t, root)

		// 3. 修复镜像后重试安装成功
		f.set(t, relMir.componentURLs["rust-std"], relMir.componentBody["rust-std"])
		in, err := ins.Install(context.Background(), root, ref)
		if err != nil {
			t.Fatalf("修复镜像后重试失败：%v", err)
		}
		assertInstalled(t, in.Dir, installed{path: "bin/rustc", content: "#!/bin/sh\necho rustc-1.85.1\n", exec: true})
	})

	t.Run("非法组件 hash 与清单外域下载地址绝不回退官方源", func(t *testing.T) {
		f := newFakeUpstream(t)
		mirrorBase := "https://rust-mirror.example.test/dist"
		mediaBase := "https://media.example.test/dist"
		relOff := registerFakeRust(t, f, OfficialRustSource, "channel-rust-1.85.1.toml", "1.85.1 (abc 2025-02-17)", "2025-02-17", "aarch64-apple-darwin", OfficialRustSource)
		relMir := registerFakeRust(t, f, mirrorBase, "channel-rust-1.85.1.toml", "1.85.1 (abc 2025-02-17)", "2025-02-17", "aarch64-apple-darwin", OfficialRustSource)
		relMedia := registerFakeRust(t, f, mediaBase, "channel-rust-1.85.1.toml", "1.85.1 (abc 2025-02-17)", "2025-02-17", "aarch64-apple-darwin", mediaBase)

		ins := NewInstaller(Sources{Rust: mirrorBase, FallbackToOfficial: true}, nil)
		ref := Ref{Name: "rust", Version: "1.85.1", Platform: "darwin/arm64", Digest: relMir.digest}

		// 非法 hash：不可回退
		badHashManifest := strings.Replace(relMir.manifestTOML, sha256Hex(relMir.componentBody["cargo"]), "not-a-hash", 1)
		f.set(t, relMir.manifestURL, []byte(badHashManifest))
		if _, err := ins.Install(context.Background(), t.TempDir(), ref); err == nil || !strings.Contains(err.Error(), StageVerify) {
			t.Fatalf("非法组件 hash 应报 %s：%v", StageVerify, err)
		}
		if n := f.hitCount(t, relOff.manifestURL); n != 0 {
			t.Errorf("非法组件 hash 不应回退官方源，实际请求 %d 次", n)
		}

		// 缺失 hash：不可回退
		emptyHashManifest := strings.Replace(relMir.manifestTOML, sha256Hex(relMir.componentBody["cargo"]), "", 1)
		f.set(t, relMir.manifestURL, []byte(emptyHashManifest))
		if _, err := ins.Install(context.Background(), t.TempDir(), ref); err == nil || !strings.Contains(err.Error(), StageVerify) {
			t.Fatalf("缺失组件 hash 应报 %s：%v", StageVerify, err)
		}
		if n := f.hitCount(t, relOff.manifestURL); n != 0 {
			t.Errorf("缺失组件 hash 不应回退官方源，实际请求 %d 次", n)
		}

		// 非字符串字段类型错误（hash = 123、manifest-version = 1）：Generate 与 Install 均不可回退官方源
		repo := writeRepo(t, map[string]string{"rust-toolchain.toml": "[toolchain]\nchannel = \"1.85.1\"\n"})
		for _, tc := range []struct {
			name    string
			content string
		}{
			{
				name:    "hash 为整数",
				content: strings.Replace(relMir.manifestTOML, fmt.Sprintf("%q", sha256Hex(relMir.componentBody["cargo"])), "123", 1),
			},
			{
				name:    "manifest-version 为整数",
				content: strings.Replace(relMir.manifestTOML, `manifest-version = "2"`, "manifest-version = 1", 1),
			},
		} {
			f.set(t, relMir.manifestURL, []byte(tc.content))
			if _, err := ins.Generate(context.Background(), repo, map[string][]string{"rust": {"darwin/arm64"}}, nil, discardf); err == nil || !strings.Contains(err.Error(), StageVerify) {
				t.Fatalf("%s：Generate 应报 %s：%v", tc.name, StageVerify, err)
			}
			if _, err := ins.Install(context.Background(), t.TempDir(), ref); err == nil || !strings.Contains(err.Error(), StageVerify) {
				t.Fatalf("%s：Install 应报 %s：%v", tc.name, StageVerify, err)
			}
			if n := f.hitCount(t, relOff.manifestURL); n != 0 {
				t.Errorf("%s 不应回退官方源，实际请求 %d 次", tc.name, n)
			}
		}

		// 镜像清单把组件 URL 指向外域 media.example.test：直接拒绝、零请求外域且不回退官方源
		f.set(t, relMir.manifestURL, []byte(relMedia.manifestTOML))
		if _, err := ins.Install(context.Background(), t.TempDir(), Ref{
			Name: "rust", Version: "1.85.1", Platform: "darwin/arm64", Digest: relMedia.digest,
		}); err == nil || !strings.Contains(err.Error(), "不在当前生效下载源下") || !strings.Contains(err.Error(), StageVerify) {
			t.Fatalf("外域组件 URL 应被拒绝：%v", err)
		}
		for comp, u := range relMedia.componentURLs {
			if n := f.hitCount(t, u); n != 0 {
				t.Errorf("不应访问外域组件 %s（%s），实际访问 %d 次", comp, u, n)
			}
		}
		if n := f.hitCount(t, relOff.manifestURL); n != 0 {
			t.Errorf("外域组件 URL 不应回退官方源，实际请求 %d 次", n)
		}
	})
}

func TestRustMirrorFallbackAndPostExtractFailure(t *testing.T) {
	t.Run("镜像不可达且开启回退时转走官方源并脱敏凭据", func(t *testing.T) {
		f := newFakeUpstream(t)
		relOff := registerFakeRust(t, f, OfficialRustSource, "channel-rust-1.85.1.toml", "1.85.1 (abc 2025-02-17)", "2025-02-17", "aarch64-apple-darwin", OfficialRustSource)

		ins := NewInstaller(Sources{
			Rust:               "https://deploy:s3cr3t-rust@down-mirror.example.test/dist",
			FallbackToOfficial: true,
		}, nil)
		in, err := ins.Install(context.Background(), t.TempDir(), Ref{
			Name: "rust", Version: "1.85.1", Platform: "darwin/arm64", Digest: relOff.digest,
		})
		if err != nil {
			t.Fatalf("回退官方源安装失败：%v", err)
		}
		if in.Source != OfficialRustSource || in.Fallback == nil {
			t.Fatalf("Installed = %+v，期望带回退说明", in)
		}
		summary := InstallSummary(in.Reused, in.Source, in.Fallback, 200*time.Millisecond)
		if strings.Contains(summary, "s3cr3t-rust") || !strings.Contains(summary, "https://***@down-mirror.example.test/dist") {
			t.Errorf("回退日志未正确脱敏：%q", summary)
		}
	})

	t.Run("缺少核心可执行文件时 PostExtract 拒绝且不回退", func(t *testing.T) {
		f := newFakeUpstream(t)
		mirrorBase := "https://rust-mirror.example.test/dist"
		emptyFmt := makeFakeRustComponentTarball(t, "1.85.1", "aarch64-apple-darwin", "rustfmt-preview", nil)
		relOff := registerFakeRust(t, f, OfficialRustSource, "channel-rust-1.85.1.toml", "1.85.1 (abc 2025-02-17)", "2025-02-17", "aarch64-apple-darwin", OfficialRustSource)
		relMir := registerFakeRust(t, f, mirrorBase, "channel-rust-1.85.1.toml", "1.85.1 (abc 2025-02-17)", "2025-02-17", "aarch64-apple-darwin", OfficialRustSource)

		newHashes := map[string]string{}
		for _, comp := range testRustComponents {
			newHashes[comp] = sha256Hex(relMir.componentBody[comp])
		}
		newHashes["rustfmt-preview"] = sha256Hex(emptyFmt)
		updatedManifest := strings.Replace(relMir.manifestTOML, sha256Hex(relMir.componentBody["rustfmt-preview"]), newHashes["rustfmt-preview"], 1)
		f.set(t, relMir.manifestURL, []byte(updatedManifest))
		f.set(t, relMir.componentURLs["rustfmt-preview"], emptyFmt)

		ins := NewInstaller(Sources{Rust: mirrorBase, FallbackToOfficial: true}, nil)
		root := t.TempDir()
		_, err := ins.Install(context.Background(), root, Ref{
			Name: "rust", Version: "1.85.1", Platform: "darwin/arm64", Digest: expectedRustBundleDigest(newHashes),
		})
		if err == nil || !strings.Contains(err.Error(), "bin/rustfmt") || !strings.Contains(err.Error(), StageExtract) {
			t.Fatalf("缺少 bin/rustfmt 应报 %s：%v", StageExtract, err)
		}
		if n := f.hitCount(t, relOff.manifestURL); n != 0 {
			t.Errorf("解包校验失败不应回退官方源，实际请求 %d 次", n)
		}
		entries, err := os.ReadDir(root)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		entries = slices.DeleteFunc(entries, func(e os.DirEntry) bool { return e.Name() == LocksDirName })
		if len(entries) != 0 {
			t.Errorf("失败后不应留下目录：%v", entries)
		}
	})
}

func TestRustManifestValidationErrors(t *testing.T) {
	t.Run("manifest-version 非 2 拒绝且不回退", func(t *testing.T) {
		f := newFakeUpstream(t)
		mirrorBase := "https://rust-mirror.example.test/dist"
		relOff := registerFakeRust(t, f, OfficialRustSource, "channel-rust-1.85.1.toml", "1.85.1 (abc)", "2025-02-17", "aarch64-apple-darwin", OfficialRustSource)
		f.set(t, mirrorBase+"/channel-rust-1.85.1.toml", []byte("manifest-version = \"1\"\ndate = \"2025-02-17\"\n"))

		ins := NewInstaller(Sources{Rust: mirrorBase, FallbackToOfficial: true}, nil)
		if _, err := ins.Install(context.Background(), t.TempDir(), Ref{
			Name: "rust", Version: "1.85.1", Platform: "darwin/arm64", Digest: relOff.digest,
		}); err == nil || !strings.Contains(err.Error(), "manifest-version") {
			t.Fatalf("Install = %v，期望报 manifest-version", err)
		}
		if n := f.hitCount(t, relOff.manifestURL); n != 0 {
			t.Errorf("manifest-version 异常不应回退官方源，实际 %d 次", n)
		}
	})

	t.Run("ResolveVersion 校验清单版本、日期与通道匹配", func(t *testing.T) {
		f := newFakeUpstream(t)
		rel1850 := registerFakeRust(t, f, OfficialRustSource, "channel-rust-1.85.1.toml", "1.85.0 (wrong)", "2025-02-17", "aarch64-apple-darwin", OfficialRustSource)
		f.set(t, OfficialRustSource+"/channel-rust-1.86.toml", []byte(rel1850.manifestTOML))
		f.set(t, OfficialRustSource+"/2025-02-18/channel-rust-stable.toml", []byte(rel1850.manifestTOML))
		f.set(t, OfficialRustSource+"/2025-02-17/channel-rust-nightly.toml", []byte(rel1850.manifestTOML))
		f.set(t, OfficialRustSource+"/2025-02-17/channel-rust-beta.toml", []byte(rel1850.manifestTOML))
		f.set(t, OfficialRustSource+"/channel-rust-nightly.toml", []byte(rel1850.manifestTOML))

		for _, tc := range []struct{ spec, want string }{
			{"1.85.1", "与声明的 1.85.1 不一致"},
			{"1.86", "不属于 1.86 系列"},
			{"stable-2025-02-18", "与 stable-2025-02-18 不一致"},
			{"nightly-2025-02-17", "不属于 nightly 通道"},
			{"beta-2025-02-17", "不属于 beta 通道"},
			{"nightly", "不属于 nightly 通道"},
		} {
			if _, err := (rustImporter{}).ResolveVersion(context.Background(), tc.spec); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("ResolveVersion(%q) = %v，期望包含 %q", tc.spec, err, tc.want)
			}
		}
	})

	t.Run("Generate 与 Install 拒绝版本与通道错配清单", func(t *testing.T) {
		f := newFakeUpstream(t)
		relStable := registerFakeRust(t, f, OfficialRustSource, "channel-rust-stable.toml", "1.85.1 (abc 2025-02-17)", "2025-02-17", "aarch64-apple-darwin", OfficialRustSource)
		relWrong := registerFakeRust(t, f, OfficialRustSource, "channel-rust-1.84.0.toml", "1.84.0 (old 2025-01-09)", "2025-01-09", "aarch64-apple-darwin", OfficialRustSource)
		// 模拟 channel-rust-1.85.1.toml 错发了 1.84.0 的完整清单
		f.set(t, OfficialRustSource+"/channel-rust-1.85.1.toml", []byte(relWrong.manifestTOML))

		repo := writeRepo(t, map[string]string{"rust-toolchain": "stable\n"})
		if _, err := Generate(context.Background(), repo, map[string][]string{"rust": {"darwin/arm64"}}, nil, discardf); err == nil || !strings.Contains(err.Error(), "与声明的 1.85.1 不一致") {
			t.Fatalf("channel-rust-1.85.1.toml 错发 1.84.0 清单时 Generate 应失败：%v", err)
		}
		if _, err := Install(context.Background(), t.TempDir(), Ref{
			Name: "rust", Version: "1.85.1", Platform: "darwin/arm64", Digest: relWrong.digest,
		}); err == nil || !strings.Contains(err.Error(), "与声明的 1.85.1 不一致") {
			t.Fatalf("channel-rust-1.85.1.toml 错发 1.84.0 清单时 Install 应失败：%v", err)
		}

		// 模拟 nightly-2025-02-17 错发同日稳定版清单：Install 必须拒绝
		f.set(t, OfficialRustSource+"/2025-02-17/channel-rust-nightly.toml", []byte(relStable.manifestTOML))
		if _, err := Install(context.Background(), t.TempDir(), Ref{
			Name: "rust", Version: "nightly-2025-02-17", Platform: "darwin/arm64", Digest: relStable.digest,
		}); err == nil || !strings.Contains(err.Error(), "不属于 nightly 通道") {
			t.Fatalf("nightly-2025-02-17 错发稳定版清单时 Install 应失败：%v", err)
		}
	})

	t.Run("清单缺组件或不可用或哈希非法", func(t *testing.T) {
		f := newFakeUpstream(t)
		rel := registerFakeRust(t, f, OfficialRustSource, "channel-rust-1.85.1.toml", "1.85.1 (abc)", "2025-02-17", "aarch64-apple-darwin", OfficialRustSource)

		f.set(t, rel.manifestURL, []byte(strings.Replace(rel.manifestTOML, "available = true", "available = false", 1)))
		if _, err := (rustImporter{}).plan(context.Background(), "1.85.1", "darwin/arm64"); err == nil || !strings.Contains(err.Error(), "没有 darwin/arm64") {
			t.Errorf("available=false 期望报错：%v", err)
		}

		f.set(t, rel.manifestURL, []byte(strings.Replace(rel.manifestTOML, sha256Hex(rel.componentBody["cargo"]), "not-a-hash", 1)))
		if _, err := (rustImporter{}).plan(context.Background(), "1.85.1", "darwin/arm64"); err == nil || !strings.Contains(err.Error(), "sha256") {
			t.Errorf("非法 hash 期望报错：%v", err)
		}

		f.set(t, rel.manifestURL, []byte("manifest-version = \"2\"\ndate = \"2025-02-17\"\n[pkg.rust]\nversion = \"1.85.1 (abc)\"\n"))
		if _, err := (rustImporter{}).plan(context.Background(), "1.85.1", "darwin/arm64"); err == nil || !strings.Contains(err.Error(), "缺少组件") {
			t.Errorf("缺少组件期望报错：%v", err)
		}
	})
}

func TestExtractWithBudgetAcrossParts(t *testing.T) {
	t.Parallel()
	part1 := writeTarGz(t, []tarEntry{{name: "p/c/a", typ: tar.TypeReg, body: strings.Repeat("a", 64)}})
	part2 := writeTarGz(t, []tarEntry{{name: "p/c/b", typ: tar.TypeReg, body: strings.Repeat("b", 64)}})
	dest := t.TempDir()
	remain := int64(100)
	if err := extractWithBudget(part1, formatTarGz, 2, dest, &remain); err != nil {
		t.Fatalf("第一包应在预算内：%v", err)
	}
	if err := extractWithBudget(part2, formatTarGz, 2, dest, &remain); !errors.Is(err, errTooLarge) {
		t.Fatalf("第二包叠加超预算应返回 errTooLarge，实际：%v", err)
	}
}

func TestRustManifestDateValidation(t *testing.T) {
	f := newFakeUpstream(t)
	mirrorBase := "https://rust-mirror.example.test/dist"
	relOff := registerFakeRust(t, f, OfficialRustSource, "channel-rust-1.85.1.toml", "1.85.1 (abc 2025-02-17)", "2025-02-17", "aarch64-apple-darwin", OfficialRustSource)
	relMir := registerFakeRust(t, f, mirrorBase, "channel-rust-1.85.1.toml", "1.85.1 (abc 2025-02-17)", "2025-02-17", "aarch64-apple-darwin", OfficialRustSource)

	ins := NewInstaller(Sources{Rust: mirrorBase, FallbackToOfficial: true}, nil)
	repo := writeRepo(t, map[string]string{"rust-toolchain": "1.85.1\n"})
	ref := Ref{Name: "rust", Version: "1.85.1", Platform: "darwin/arm64", Digest: relMir.digest}

	for _, badDate := range []string{"", "2025-02-30"} {
		badManifest := strings.Replace(relMir.manifestTOML, `date = "2025-02-17"`, fmt.Sprintf("date = %q", badDate), 1)
		f.set(t, relMir.manifestURL, []byte(badManifest))

		if _, err := ins.Generate(context.Background(), repo, map[string][]string{"rust": {"darwin/arm64"}}, nil, discardf); err == nil || !strings.Contains(err.Error(), StageVerify) || !strings.Contains(err.Error(), "发布日期") {
			t.Fatalf("date=%q 时 Generate 应报 %s：%v", badDate, StageVerify, err)
		}
		if _, err := ins.Install(context.Background(), t.TempDir(), ref); err == nil || !strings.Contains(err.Error(), StageVerify) || !strings.Contains(err.Error(), "发布日期") {
			t.Fatalf("date=%q 时 Install 应报 %s：%v", badDate, StageVerify, err)
		}
		if n := f.hitCount(t, relOff.manifestURL); n != 0 {
			t.Errorf("date=%q 非法日期不应回退官方源，实际请求 %d 次", badDate, n)
		}
	}
}

func TestRustPinnedStableConsistency(t *testing.T) {
	f := newFakeUpstream(t)
	mirrorBase := "https://rust-mirror.example.test/dist"
	relOff := registerFakeRust(t, f, OfficialRustSource, "channel-rust-1.85.1.toml", "1.85.1 (abc 2025-02-17)", "2025-02-17", "aarch64-apple-darwin", OfficialRustSource)
	f.set(t, OfficialRustSource+"/2025-02-17/channel-rust-stable.toml", []byte(relOff.manifestTOML))

	pinned := registerFakeRust(t, f, mirrorBase, "2025-02-17/channel-rust-stable.toml", "1.85.1 (abc 2025-02-17)", "2025-02-17", "aarch64-apple-darwin", OfficialRustSource)
	otherCargo := makeFakeRustComponentTarball(t, "1.85.1", "aarch64-apple-darwin", "cargo", []tarEntry{
		{name: "bin/cargo", typ: tar.TypeReg, mode: 0o755, body: "#!/bin/sh\necho cargo-other\n"},
	})
	otherCargoHash := sha256Hex(otherCargo)
	pinnedCargoHash := sha256Hex(pinned.componentBody["cargo"])

	ins := NewInstaller(Sources{Rust: mirrorBase, FallbackToOfficial: true}, nil)
	repo := writeRepo(t, map[string]string{"rust-toolchain": "stable-2025-02-17\n"})
	exactURL := mirrorBase + "/channel-rust-1.85.1.toml"

	// 日期为次日且 Cargo 组件不同
	diffDateAndCargo := strings.Replace(pinned.manifestTOML, `date = "2025-02-17"`, `date = "2025-02-18"`, 1)
	diffDateAndCargo = strings.Replace(diffDateAndCargo, pinnedCargoHash, otherCargoHash, 1)
	f.set(t, exactURL, []byte(diffDateAndCargo))
	if _, err := ins.Generate(context.Background(), repo, map[string][]string{"rust": {"darwin/arm64"}}, nil, discardf); err == nil || !strings.Contains(err.Error(), StageVerify) || !strings.Contains(err.Error(), "发布日期") {
		t.Fatalf("日期与组件错配应报 %s：%v", StageVerify, err)
	}

	// 同日但 Cargo 组件摘要不同
	sameDateDiffCargo := strings.Replace(pinned.manifestTOML, pinnedCargoHash, otherCargoHash, 1)
	f.set(t, exactURL, []byte(sameDateDiffCargo))
	if _, err := ins.Generate(context.Background(), repo, map[string][]string{"rust": {"darwin/arm64"}}, nil, discardf); err == nil || !strings.Contains(err.Error(), StageVerify) || !strings.Contains(err.Error(), "组件摘要") {
		t.Fatalf("同日组件摘要错配应报 %s：%v", StageVerify, err)
	}

	// 组件摘要一致但日期为次日
	diffDateSameCargo := strings.Replace(pinned.manifestTOML, `date = "2025-02-17"`, `date = "2025-02-18"`, 1)
	f.set(t, exactURL, []byte(diffDateSameCargo))
	if _, err := ins.Generate(context.Background(), repo, map[string][]string{"rust": {"darwin/arm64"}}, nil, discardf); err == nil || !strings.Contains(err.Error(), StageVerify) || !strings.Contains(err.Error(), "发布日期") {
		t.Fatalf("仅日期错配应报 %s：%v", StageVerify, err)
	}

	// 同日且组件摘要一致但 pkg.rust.version 文本不同
	diffVerText := strings.Replace(pinned.manifestTOML, `version = "1.85.1 (abc 2025-02-17)"`, `version = "1.85.1 (zzz 2025-02-17)"`, 1)
	f.set(t, exactURL, []byte(diffVerText))
	if _, err := ins.Generate(context.Background(), repo, map[string][]string{"rust": {"darwin/arm64"}}, nil, discardf); err == nil || !strings.Contains(err.Error(), StageVerify) || !strings.Contains(err.Error(), "pkg.rust.version") {
		t.Fatalf("pkg.rust.version 文本错配应报 %s：%v", StageVerify, err)
	}
	if n := f.hitCount(t, relOff.manifestURL); n != 0 {
		t.Errorf("清单一致性校验失败不应回退官方源，实际请求 %d 次", n)
	}

	// 两份清单完全一致时正常锁定并可安装
	f.set(t, exactURL, []byte(pinned.manifestTOML))
	lock, err := ins.Generate(context.Background(), repo, map[string][]string{"rust": {"darwin/arm64"}}, nil, discardf)
	if err != nil {
		t.Fatalf("清单一致时 Generate = %v", err)
	}
	assertLock(t, lock, map[string]*LockEntry{
		"rust": {Name: "rust", Version: "1.85.1", Platforms: map[string]string{"darwin/arm64": pinned.digest}},
	})
	if _, err := ins.Install(context.Background(), t.TempDir(), Ref{
		Name: "rust", Version: "1.85.1", Platform: "darwin/arm64", Digest: pinned.digest,
	}); err != nil {
		t.Fatalf("Install = %v", err)
	}
}

func TestRustGenerateRejectsInvalidToolchainDeclaration(t *testing.T) {
	f := newFakeUpstream(t)
	rel := registerFakeRust(t, f, OfficialRustSource, "channel-rust-1.85.1.toml", "1.85.1 (abc 2025-02-17)", "2025-02-17", "aarch64-apple-darwin", OfficialRustSource)

	badRepo := writeRepo(t, map[string]string{
		"rust-toolchain.toml": "[toolchain]\nchannel = 1.84\n",
		"Cargo.toml":          "[package]\nname = \"demo\"\nrust-version = \"1.85.1\"\n",
	})
	if _, err := Generate(context.Background(), badRepo, map[string][]string{"rust": {"darwin/arm64"}}, nil, discardf); err == nil || !strings.Contains(err.Error(), "rust-toolchain.toml") || !strings.Contains(err.Error(), "toolchain.channel") {
		t.Fatalf("数值 channel 应拒绝锁定并指出文件与字段，实际：%v", err)
	}

	fallbackRepo := writeRepo(t, map[string]string{
		"rust-toolchain.toml": "[toolchain]\nprofile = \"minimal\"\n",
		"Cargo.toml":          "[package]\nname = \"demo\"\nrust-version = \"1.85.1\"\n",
	})
	lock, err := Generate(context.Background(), fallbackRepo, map[string][]string{"rust": {"darwin/arm64"}}, nil, discardf)
	if err != nil {
		t.Fatalf("缺少 channel 时回退 Cargo.toml 应成功：%v", err)
	}
	assertLock(t, lock, map[string]*LockEntry{
		"rust": {Name: "rust", Version: "1.85.1", Platforms: map[string]string{"darwin/arm64": rel.digest}},
	})
}

func TestRustOldLockConsistencyAndMixedPlatforms(t *testing.T) {
	f := newFakeUpstream(t)
	mirrorBase := "https://rust-mirror.example.test/dist"
	relOff := registerFakeRust(t, f, OfficialRustSource, "channel-rust-1.85.1.toml", "1.85.1 (abc 2025-02-17)", "2025-02-17", "aarch64-apple-darwin", OfficialRustSource)
	f.set(t, OfficialRustSource+"/2025-02-17/channel-rust-stable.toml", []byte(relOff.manifestTOML))

	darwinRel := registerFakeRust(t, f, mirrorBase, "channel-rust-1.85.1.toml", "1.85.1 (abc 2025-02-17)", "2025-02-17", "aarch64-apple-darwin", OfficialRustSource)
	linuxRel := registerFakeRust(t, f, mirrorBase, "unused-linux-only.toml", "1.85.1 (abc 2025-02-17)", "2025-02-17", "x86_64-unknown-linux-gnu", OfficialRustSource)
	_, linuxTargets, ok := strings.Cut(linuxRel.manifestTOML, "\n[pkg.\"cargo\"")
	if !ok {
		t.Fatal("测试夹具缺少 linux 目标段")
	}
	dualManifest := darwinRel.manifestTOML + "\n[pkg.\"cargo\"" + linuxTargets
	f.set(t, mirrorBase+"/channel-rust-1.85.1.toml", []byte(dualManifest))
	f.set(t, mirrorBase+"/2025-02-17/channel-rust-stable.toml", []byte(dualManifest))

	ins := NewInstaller(Sources{Rust: mirrorBase, FallbackToOfficial: true}, nil)
	old, err := ins.Generate(context.Background(), writeRepo(t, map[string]string{"rust-toolchain": "1.85.1\n"}), map[string][]string{"rust": {"darwin/arm64"}}, nil, discardf)
	if err != nil {
		t.Fatalf("生成旧 lockfile 失败：%v", err)
	}

	otherCargo := makeFakeRustComponentTarball(t, "1.85.1", "aarch64-apple-darwin", "cargo", []tarEntry{
		{name: "bin/cargo", typ: tar.TypeReg, mode: 0o755, body: "#!/bin/sh\necho cargo-other\n"},
	})
	otherCargoHash := sha256Hex(otherCargo)
	pinnedCargoHash := sha256Hex(darwinRel.componentBody["cargo"])

	repos := []struct {
		name  string
		files map[string]string
	}{
		{"单固定日期声明", map[string]string{"rust-toolchain": "stable-2025-02-17\n"}},
		{"双声明混合", map[string]string{"a/rust-toolchain": "stable-2025-02-17\n", "b/rust-toolchain": "1.85.1\n"}},
	}
	mismatches := []struct {
		name     string
		manifest string
		want     string
	}{
		{"仅日期错配", strings.Replace(dualManifest, `date = "2025-02-17"`, `date = "2025-02-18"`, 1), "发布日期"},
		{"仅组件摘要错配", strings.Replace(dualManifest, pinnedCargoHash, otherCargoHash, 1), "组件摘要"},
		{"日期与组件同时错配", strings.Replace(strings.Replace(dualManifest, `date = "2025-02-17"`, `date = "2025-02-18"`, 1), pinnedCargoHash, otherCargoHash, 1), "发布日期"},
	}
	for _, r := range repos {
		repo := writeRepo(t, r.files)
		for _, m := range mismatches {
			f.set(t, mirrorBase+"/channel-rust-1.85.1.toml", []byte(m.manifest))
			if _, err := ins.Generate(context.Background(), repo, map[string][]string{"rust": {"darwin/arm64"}}, old, discardf); err == nil || !strings.Contains(err.Error(), StageVerify) || !strings.Contains(err.Error(), m.want) {
				t.Fatalf("%s / %s：旧锁命中时应报 %s（%s），实际：%v", r.name, m.name, StageVerify, m.want, err)
			}
		}
	}

	// 恢复一致清单：旧 lockfile 中已有平台的摘要与清单不一致时必须明确拒绝，不静默沿用或替换
	f.set(t, mirrorBase+"/channel-rust-1.85.1.toml", []byte(dualManifest))
	staleOld := &Lock{Entries: map[string]*LockEntry{
		"rust": {Name: "rust", Version: "1.85.1", Platforms: map[string]string{"darwin/arm64": cas.DigestPrefix + strings.Repeat("1", 64)}},
	}}
	if _, err := ins.Generate(context.Background(), writeRepo(t, map[string]string{"rust-toolchain": "1.85.1\n"}), map[string][]string{"rust": {"darwin/arm64"}}, staleOld, discardf); err == nil || !strings.Contains(err.Error(), StageVerify) || !strings.Contains(err.Error(), "旧 lockfile") {
		t.Fatalf("旧锁摘要与清单不一致应报 %s：%v", StageVerify, err)
	}
	if n := f.hitCount(t, relOff.manifestURL); n != 0 {
		t.Errorf("旧锁校验失败不应回退官方源，实际请求 %d 次", n)
	}

	// 清单一致且旧锁匹配时，保留旧平台并补充新平台
	mixedRepo := writeRepo(t, map[string]string{"a/rust-toolchain": "stable-2025-02-17\n", "b/rust-toolchain": "1.85.1\n"})
	lock, err := ins.Generate(context.Background(), mixedRepo, map[string][]string{"rust": {"darwin/arm64", "linux/amd64"}}, old, discardf)
	if err != nil {
		t.Fatalf("旧平台 + 新平台一致时 Generate = %v", err)
	}
	assertLock(t, lock, map[string]*LockEntry{
		"rust": {
			Name:    "rust",
			Version: "1.85.1",
			Platforms: map[string]string{
				"darwin/arm64": darwinRel.digest,
				"linux/amd64":  linuxRel.digest,
			},
		},
	})
}

func TestRustGenerateUnreadableAndWorkspaceExplicit(t *testing.T) {
	f := newFakeUpstream(t)
	rel := registerFakeRust(t, f, OfficialRustSource, "channel-rust-1.85.1.toml", "1.85.1 (abc 2025-02-17)", "2025-02-17", "aarch64-apple-darwin", OfficialRustSource)

	t.Run("rust-toolchain.toml 不可读时 Generate 报错而不回退锁定 Cargo 版本", func(t *testing.T) {
		repo := writeRepo(t, map[string]string{
			"rust-toolchain.toml": "[toolchain]\nchannel = \"nightly\"\n",
			"Cargo.toml":          "[package]\nname = \"demo\"\nrust-version = \"1.85.1\"\n",
		})
		p := filepath.Join(repo, "rust-toolchain.toml")
		if err := os.Chmod(p, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(p, 0o644) })
		if _, err := os.ReadFile(p); err == nil {
			t.Skip("当前用户可读取 000 权限文件")
		}
		if _, err := Generate(context.Background(), repo, map[string][]string{"rust": {"darwin/arm64"}}, nil, discardf); err == nil || !strings.Contains(err.Error(), "读取 rust-toolchain.toml") {
			t.Fatalf("不可读 rust-toolchain.toml 时 Generate 应报错，实际：%v", err)
		}
	})

	t.Run("显式指定继承工作区的成员文件与目录均可成功生成 lockfile", func(t *testing.T) {
		base := map[string]string{
			"Cargo.toml":             "[workspace]\nmembers = [\"crates/demo\"]\n[workspace.package]\nrust-version = \"1.85.1\"\n",
			"crates/demo/Cargo.toml": "[package]\nname = \"demo\"\nrust-version.workspace = true\n",
		}
		for _, target := range []string{"crates/demo/Cargo.toml", "crates/demo"} {
			files := maps.Clone(base)
			files[ConfigPath] = fmt.Sprintf("[declarations]\nrust = %q\n", target)
			lock, err := Generate(context.Background(), writeRepo(t, files), map[string][]string{"rust": {"darwin/arm64"}}, nil, discardf)
			if err != nil {
				t.Fatalf("rust=%q：Generate = %v", target, err)
			}
			assertLock(t, lock, map[string]*LockEntry{
				"rust": {Name: "rust", Version: "1.85.1", Platforms: map[string]string{"darwin/arm64": rel.digest}},
			})
		}
	})
}
