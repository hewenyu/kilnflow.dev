package toolchain

import (
	"archive/tar"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/cas"
)

func registerCppUpstream(t *testing.T, f *fakeUpstream) (cmakeMac, cmakeLinux, cmakeWin, ninjaLinux, ninjaWin, sccacheLinux, sccacheWin fakeRelease) {
	t.Helper()

	f.setJSON(t, "https://api.github.com/repos/Kitware/CMake/releases", []githubRelease{
		{TagName: "v4.1.0-rc1", Prerelease: true},
		{TagName: "v4.0.2"},
		{TagName: "v3.31.6"},
		{TagName: "v3.28.3"},
	})
	f.setJSON(t, "https://api.github.com/repos/ninja-build/ninja/releases", []githubRelease{
		{TagName: "v1.14.0-rc1", Prerelease: true},
		{TagName: "v1.13.2"},
		{TagName: "v1.12.1"},
	})
	f.setJSON(t, "https://api.github.com/repos/mozilla/sccache/releases", []githubRelease{
		{TagName: "v0.24.0-rc1", Draft: true},
		{TagName: "v0.23.0"},
		{TagName: "v0.22.1"},
	})

	cmakeBase := "https://github.com/Kitware/CMake/releases/download/v4.0.2/"
	cmakeMac = newRelease(cmakeBase+"cmake-4.0.2-macos-universal.tar.gz", tarGzBytes(t, []tarEntry{
		{name: "cmake-4.0.2-macos-universal/CMake.app/Contents/bin/cmake", typ: tar.TypeReg, mode: 0o755, body: "cmake-mac"},
		{name: "cmake-4.0.2-macos-universal/CMake.app/Contents/bin/ctest", typ: tar.TypeReg, mode: 0o755, body: "ctest-mac"},
		{name: "cmake-4.0.2-macos-universal/CMake.app/Contents/bin/cpack", typ: tar.TypeReg, mode: 0o755, body: "cpack-mac"},
	}))
	cmakeLinux = newRelease(cmakeBase+"cmake-4.0.2-linux-x86_64.tar.gz", tarGzBytes(t, []tarEntry{
		{name: "cmake-4.0.2-linux-x86_64/bin/cmake", typ: tar.TypeReg, mode: 0o755, body: "cmake-linux"},
		{name: "cmake-4.0.2-linux-x86_64/bin/ctest", typ: tar.TypeReg, mode: 0o755, body: "ctest-linux"},
		{name: "cmake-4.0.2-linux-x86_64/bin/cpack", typ: tar.TypeReg, mode: 0o755, body: "cpack-linux"},
	}))
	cmakeWin = newRelease(cmakeBase+"cmake-4.0.2-windows-x86_64.zip", zipBytes(t, []zipEntry{
		{name: "cmake-4.0.2-windows-x86_64/bin/cmake.exe", mode: 0o755, body: "cmake-win"},
		{name: "cmake-4.0.2-windows-x86_64/bin/ctest.exe", mode: 0o755, body: "ctest-win"},
		{name: "cmake-4.0.2-windows-x86_64/bin/cpack.exe", mode: 0o755, body: "cpack-win"},
	}))
	f.set(t, cmakeBase+"cmake-4.0.2-SHA-256.txt", fmt.Appendf(nil,
		"%s  cmake-4.0.2-macos-universal.tar.gz\n%s  cmake-4.0.2-linux-x86_64.tar.gz\n%s  cmake-4.0.2-windows-x86_64.zip\n",
		sha256Hex(cmakeMac.body), sha256Hex(cmakeLinux.body), sha256Hex(cmakeWin.body)))
	f.set(t, cmakeMac.url, cmakeMac.body)
	f.set(t, cmakeLinux.url, cmakeLinux.body)
	f.set(t, cmakeWin.url, cmakeWin.body)

	ninjaBase := "https://github.com/ninja-build/ninja/releases/download/v1.13.2/"
	ninjaLinux = newRelease(ninjaBase+"ninja-linux.zip", zipBytes(t, []zipEntry{
		{name: "ninja", mode: 0o644, body: "ninja-linux"},
	}))
	ninjaWin = newRelease(ninjaBase+"ninja-win.zip", zipBytes(t, []zipEntry{
		{name: "ninja.exe", mode: 0o644, body: "ninja-win"},
	}))
	f.set(t, ninjaLinux.url, ninjaLinux.body)
	f.set(t, ninjaWin.url, ninjaWin.body)

	sccacheBase := "https://github.com/mozilla/sccache/releases/download/v0.23.0/"
	sccacheLinux = newRelease(sccacheBase+"sccache-v0.23.0-x86_64-unknown-linux-musl.tar.gz", tarGzBytes(t, []tarEntry{
		{name: "sccache-v0.23.0-x86_64-unknown-linux-musl/sccache", typ: tar.TypeReg, mode: 0o644, body: "sccache-linux"},
	}))
	sccacheWin = newRelease(sccacheBase+"sccache-v0.23.0-x86_64-pc-windows-msvc.tar.gz", tarGzBytes(t, []tarEntry{
		{name: "sccache-v0.23.0-x86_64-pc-windows-msvc/sccache.exe", typ: tar.TypeReg, mode: 0o755, body: "sccache-win"},
	}))
	f.set(t, sccacheLinux.url+".sha256", []byte(sha256Hex(sccacheLinux.body)+"\n"))
	f.set(t, sccacheWin.url+".sha256", []byte(sha256Hex(sccacheWin.body)+"  sccache-v0.23.0-x86_64-pc-windows-msvc.tar.gz\n"))
	f.set(t, sccacheLinux.url, sccacheLinux.body)
	f.set(t, sccacheWin.url, sccacheWin.body)
	return
}

func TestParseCMakeVersionFiles(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		src  string
		want string
		ok   bool
	}{
		{
			name: "标准最低版本",
			src:  "cmake_minimum_required(VERSION 3.20)\nproject(demo)\n",
			want: ">=3.20",
			ok:   true,
		},
		{
			name: "跳过行注释与块注释",
			src:  "# cmake_minimum_required(VERSION 2.8)\n#[[ cmake_minimum_required(VERSION 3.5) ]]\n#[=[\ncmake_minimum_required(VERSION 3.10)\n]=]\nCMAKE_MINIMUM_REQUIRED(\n  VERSION 3.24.2...3.31 FATAL_ERROR\n)\n",
			want: ">=3.24.2",
			ok:   true,
		},
		{
			name: "四段版本截断到三段",
			src:  `cmake_minimum_required(VERSION "3.28.1.0")`,
			want: ">=3.28.1",
			ok:   true,
		},
		{
			name: "不是同名命令不误匹配",
			src:  "my_cmake_minimum_required(VERSION 3.20)\n",
			ok:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, ok := parseCMakeListsVersion([]byte(tc.src), "CMakeLists.txt")
			if ok != tc.ok || d.Spec != tc.want {
				t.Fatalf("parseCMakeListsVersion = (%+v, %v)，期望 (%q, %v)", d, ok, tc.want, tc.ok)
			}
		})
	}

	presets, ok := parseCMakePresetsVersion([]byte(`{"version":6,"cmakeMinimumRequired":{"major":3,"minor":28,"patch":0}}`), "CMakePresets.json")
	if !ok || presets.Spec != ">=3.28.0" {
		t.Fatalf("parseCMakePresetsVersion = (%+v, %v)", presets, ok)
	}
}

func TestWindowsAndUnixCppRuntimesResolveGenerateAndInstall(t *testing.T) {
	f := newFakeUpstream(t)
	cmakeMac, cmakeLinux, cmakeWin, ninjaLinux, ninjaWin, sccacheLinux, sccacheWin := registerCppUpstream(t, f)
	ctx := context.Background()

	repo := writeRepo(t, map[string]string{
		"CMakeLists.txt":                 "cmake_minimum_required(VERSION 3.20...3.31)\nproject(app LANGUAGES CXX)\n",
		"third_party/fmt/CMakeLists.txt": "cmake_minimum_required(VERSION 3.10)\n",
	})
	needs := map[string][]string{
		"cmake":   {"darwin/arm64", "linux/amd64", "windows/amd64"},
		"ninja":   {"linux/amd64", "windows/amd64"},
		"sccache": {"linux/amd64", "windows/amd64"},
	}
	lock, err := Generate(ctx, repo, needs, nil, discardf)
	if err != nil {
		t.Fatalf("Generate = %v", err)
	}
	if lock.Entries["cmake"].Version != "4.0.2" {
		t.Fatalf("cmake version = %q，期望 4.0.2", lock.Entries["cmake"].Version)
	}
	if lock.Entries["ninja"].Version != "1.13.2" {
		t.Fatalf("ninja version = %q，期望 1.13.2", lock.Entries["ninja"].Version)
	}
	if lock.Entries["sccache"].Version != "0.23.0" {
		t.Fatalf("sccache version = %q，期望 0.23.0", lock.Entries["sccache"].Version)
	}
	if got := lock.Entries["cmake"].Platforms["darwin/arm64"]; got != cmakeMac.digest {
		t.Errorf("cmake darwin digest = %q，期望 %q", got, cmakeMac.digest)
	}
	if got := lock.Entries["cmake"].Platforms["linux/amd64"]; got != cmakeLinux.digest {
		t.Errorf("cmake linux digest = %q，期望 %q", got, cmakeLinux.digest)
	}
	if got := lock.Entries["cmake"].Platforms["windows/amd64"]; got != cmakeWin.digest {
		t.Errorf("cmake win digest = %q，期望 %q", got, cmakeWin.digest)
	}
	if got := lock.Entries["ninja"].Platforms["linux/amd64"]; got != ninjaLinux.digest {
		t.Errorf("ninja linux digest = %q，期望 %q", got, ninjaLinux.digest)
	}
	if got := lock.Entries["ninja"].Platforms["windows/amd64"]; got != ninjaWin.digest {
		t.Errorf("ninja win digest = %q，期望 %q", got, ninjaWin.digest)
	}
	if got := lock.Entries["sccache"].Platforms["linux/amd64"]; got != sccacheLinux.digest {
		t.Errorf("sccache linux digest = %q，期望 %q", got, sccacheLinux.digest)
	}
	if got := lock.Entries["sccache"].Platforms["windows/amd64"]; got != sccacheWin.digest {
		t.Errorf("sccache win digest = %q，期望 %q", got, sccacheWin.digest)
	}

	root := t.TempDir()
	inMac, err := Install(ctx, root, Ref{Name: "cmake", Version: "4.0.2", Platform: "darwin/arm64", Digest: cmakeMac.digest})
	if err != nil {
		t.Fatalf("Install cmake darwin = %v", err)
	}
	if !slices.Equal(inMac.Meta.Env["PATH"].PrependPaths, []string{"CMake.app/Contents/bin"}) {
		t.Errorf("cmake darwin PATH = %+v", inMac.Meta.Env["PATH"])
	}
	inWin, err := Install(ctx, root, Ref{Name: "cmake", Version: "4.0.2", Platform: "windows/amd64", Digest: cmakeWin.digest})
	if err != nil {
		t.Fatalf("Install cmake win = %v", err)
	}
	if !slices.Equal(inWin.Meta.Env["PATH"].PrependPaths, []string{"bin"}) {
		t.Errorf("cmake win PATH = %+v", inWin.Meta.Env["PATH"])
	}
	inNinja, err := Install(ctx, root, Ref{Name: "ninja", Version: "1.13.2", Platform: "linux/amd64", Digest: ninjaLinux.digest})
	if err != nil {
		t.Fatalf("Install ninja linux = %v", err)
	}
	if st, err := os.Stat(filepath.Join(inNinja.Dir, "ninja")); err != nil || (runtime.GOOS != "windows" && st.Mode().Perm()&0o111 == 0) {
		t.Errorf("ninja 应存在且在 Unix 上具备可执行位：%v %v", st, err)
	}
	inSccache, err := Install(ctx, root, Ref{Name: "sccache", Version: "0.23.0", Platform: "linux/amd64", Digest: sccacheLinux.digest})
	if err != nil {
		t.Fatalf("Install sccache linux = %v", err)
	}
	if st, err := os.Stat(filepath.Join(inSccache.Dir, "sccache")); err != nil || (runtime.GOOS != "windows" && st.Mode().Perm()&0o111 == 0) {
		t.Errorf("sccache 应存在且在 Unix 上具备可执行位：%v %v", st, err)
	}
}

func TestRuntimesTomlVersionsAndNinjaLockReuse(t *testing.T) {
	f := newFakeUpstream(t)
	_, _, _, ninjaLinux, ninjaWin, _, _ := registerCppUpstream(t, f)
	ctx := context.Background()

	ninja112Base := "https://github.com/ninja-build/ninja/releases/download/v1.12.1/"
	ninja112Win := newRelease(ninja112Base+"ninja-win.zip", zipBytes(t, []zipEntry{{name: "ninja.exe", mode: 0o644, body: "ninja-1.12.1-win"}}))
	f.set(t, ninja112Win.url, ninja112Win.body)

	repo := writeRepo(t, map[string]string{
		".kiln/runtimes.toml": "[versions]\ncmake = \"4.0.2\"\n",
	})
	old := &Lock{Entries: map[string]*LockEntry{
		"ninja": {Name: "ninja", Version: "1.12.1", Platforms: map[string]string{"linux/amd64": ninjaLinux.digest}},
	}}
	lock, err := Generate(ctx, repo, map[string][]string{
		"cmake": {"linux/amd64"},
		"ninja": {"linux/amd64", "windows/amd64"},
	}, old, discardf)
	if err != nil {
		t.Fatalf("Generate = %v", err)
	}
	if lock.Entries["cmake"].Version != "4.0.2" {
		t.Fatalf("cmake = %q，期望 4.0.2", lock.Entries["cmake"].Version)
	}
	if f.hitCount(t, "https://api.github.com/repos/Kitware/CMake/releases") != 0 {
		t.Errorf("精确版本不应请求 GitHub releases API")
	}
	if lock.Entries["ninja"].Version != "1.12.1" {
		t.Fatalf("未声明版本时应沿用旧 lockfile 版本 1.12.1，实际 %q", lock.Entries["ninja"].Version)
	}
	if lock.Entries["ninja"].Platforms["windows/amd64"] != ninja112Win.digest {
		t.Errorf("新增平台应补算 1.12.1 摘要，实际 %q", lock.Entries["ninja"].Platforms["windows/amd64"])
	}
	_ = ninjaWin

	dupRepo := writeRepo(t, map[string]string{
		".kiln/runtimes.toml": "[versions]\ncmake = \"4.0.2\"\n[declarations]\ncmake = \"CMakeLists.txt\"\n",
	})
	if _, err := Generate(ctx, dupRepo, map[string][]string{"cmake": {"linux/amd64"}}, nil, discardf); err == nil || !strings.Contains(err.Error(), "不能同时出现") {
		t.Fatalf("同时写 [versions] 和 [declarations] 应报错：%v", err)
	}
}

func TestCppPlatformGuardsAndMirrorTamper(t *testing.T) {
	f := newFakeUpstream(t)
	_, _, _, ninjaLinux, _, sccacheLinux, _ := registerCppUpstream(t, f)
	defaultIns := NewInstaller(Sources{}, nil)
	ctx := context.Background()

	if _, err := importers["cmake"].Artifact(ctx, defaultIns, "4.0.2", "linux/amd64/musl"); err == nil || !strings.Contains(err.Error(), "musl") {
		t.Errorf("CMake musl 应拒绝：%v", err)
	}
	if _, err := importers["ninja"].Artifact(ctx, defaultIns, "1.13.2", "linux/amd64/musl"); err == nil || !strings.Contains(err.Error(), "musl") {
		t.Errorf("Ninja musl 应拒绝：%v", err)
	}
	if art, err := importers["sccache"].Artifact(ctx, defaultIns, "0.23.0", "linux/amd64/musl"); err != nil || art.SHA256 != sha256Hex(sccacheLinux.body) {
		t.Errorf("sccache musl 应支持：%v %+v", err, art)
	}

	mirrorNinja := "https://mirror.example.com/ninja/v1.13.2/ninja-linux.zip"
	f.set(t, mirrorNinja, []byte("tampered"))
	ins := NewInstaller(Sources{Ninja: "https://mirror.example.com/ninja", FallbackToOfficial: true}, nil)
	_, err := ins.Install(ctx, t.TempDir(), Ref{Name: "ninja", Version: "1.13.2", Platform: "linux/amd64", Digest: ninjaLinux.digest})
	if err == nil || !strings.Contains(err.Error(), "不一致") {
		t.Fatalf("镜像篡改包应校验失败：%v", err)
	}
	if f.hitCount(t, ninjaLinux.url) != 0 {
		t.Errorf("SHA-256 校验失败绝不应回退官方源，官方源被请求了 %d 次", f.hitCount(t, ninjaLinux.url))
	}

	// 镜像返回正确内容时无需官方源即可冷安装
	f.set(t, mirrorNinja, ninjaLinux.body)
	in, err := ins.Install(ctx, t.TempDir(), Ref{Name: "ninja", Version: "1.13.2", Platform: "linux/amd64", Digest: ninjaLinux.digest})
	if err != nil {
		t.Fatalf("镜像冷安装 ninja 失败：%v", err)
	}
	if in.Source != "https://mirror.example.com/ninja" || in.Fallback != nil {
		t.Errorf("镜像冷安装结果异常：%+v", in)
	}
	if cas.Digest(ninjaLinux.body) != ninjaLinux.digest {
		t.Fatal("digest 断言不一致")
	}
	_ = fs.ModeDir
}

func TestParseCMakeListsVersionUnicodeByteExpansion(t *testing.T) {
	t.Parallel()
	src := "set(AUTHOR \"İstanbul Ⱥ ẞ\")\ncmake_minimum_required(VERSION 3.28)\nproject(demo)\n"
	got, ok := parseCMakeListsVersion([]byte(src), "CMakeLists.txt")
	if !ok || got.Spec != ">=3.28" {
		t.Fatalf("含变长 Unicode 字符时 parseCMakeListsVersion = %+v, %v，期望 >=3.28", got, ok)
	}
}
