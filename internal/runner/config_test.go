package runner

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/toolchain"
)

// 没有 config.toml 时使用默认值。
func TestLoadConfigDefaults(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if c.Dir != dir || c.MaxJobs != 4 || c.ReserveCPU != 2 || c.ReserveMemory != "4Gi" || c.Docker != "docker" || c.Buildkit || c.KeepWorkspaces {
		t.Errorf("默认配置 = %+v", c)
	}
	if c.reserveMemoryBytes() != 4<<30 {
		t.Errorf("reserveMemoryBytes = %d", c.reserveMemoryBytes())
	}
	if c.LogDir() != filepath.Join(dir, "logs") || c.home().ConsolePath() != filepath.Join(dir, "logs", "runner.out.log") {
		t.Errorf("LogDir = %s，consolePath = %s", c.LogDir(), c.home().ConsolePath())
	}
}

func TestLoadConfigFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "config.toml"), `
server = "https://kiln.example.com/"
name = "mini-01"
max_jobs = 0
reserve_cpu = 1.5
reserve_memory = "512Mi"
extra_path = ["/opt/homebrew/bin"]
docker = "-"
buildkit = true
oci_platforms = ["linux/amd64"]
keep_workspaces = true
`)
	c, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if c.Server != "https://kiln.example.com" {
		t.Errorf("server 应去掉末尾的 /：%q", c.Server)
	}
	if c.MaxJobs != defaultMaxJobs {
		t.Errorf("max_jobs = 0 时取默认值，实际 %d", c.MaxJobs)
	}
	if c.Name != "mini-01" || c.ReserveCPU != 1.5 || c.reserveMemoryBytes() != 512<<20 || c.Docker != dockerDisabled ||
		!c.Buildkit || !c.KeepWorkspaces || !slices.Equal(c.ExtraPath, []string{"/opt/homebrew/bin"}) || !slices.Equal(c.OCIPlatforms, []string{"linux/amd64"}) {
		t.Errorf("配置 = %+v", c)
	}
	if c.Dir != dir {
		t.Errorf("Dir = %q，不来自文件", c.Dir)
	}
}

func TestLoadConfigInvalid(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "config.toml"), "max_jobs = = 1")
	if _, err := LoadConfig(dir); err == nil || !strings.Contains(err.Error(), "config.toml") {
		t.Errorf("LoadConfig = %v，期望带文件名的错误", err)
	}
}

// config.toml 无法访问（不是"不存在"）时报错，而不是悄悄使用默认配置。
func TestLoadConfigUnreadable(t *testing.T) {
	t.Parallel()
	notDir := filepath.Join(t.TempDir(), "file")
	mustWrite(t, notDir, "")
	if _, err := LoadConfig(notDir); err == nil || !strings.Contains(err.Error(), "config.toml") {
		t.Errorf("LoadConfig = %v，期望带文件名的错误", err)
	}
}

// reserve_memory 无法解析时按默认的 4Gi 计算。
func TestReserveMemoryInvalid(t *testing.T) {
	t.Parallel()
	c := &Config{ReserveMemory: "lots"}
	if c.reserveMemoryBytes() != defaultReserveMemoryBytes {
		t.Errorf("reserveMemoryBytes = %d", c.reserveMemoryBytes())
	}
}

// Save 写出的文件能被 LoadConfig 读回。
func TestConfigSaveRoundTrip(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "new")
	c := &Config{Dir: dir, Server: "https://kiln.example.com", Name: "n", MaxJobs: 3, ReserveCPU: 1, ReserveMemory: "2Gi", ExtraPath: []string{"/x"}, Docker: "podman"}
	if err := c.Save(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(b), "# kiln-runner 配置") || strings.Contains(string(b), dir) {
		t.Errorf("config.toml：\n%s", b)
	}
	got, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Server != c.Server || got.Name != c.Name || got.MaxJobs != 3 || got.ReserveMemory != "2Gi" || got.Docker != "podman" || !slices.Equal(got.ExtraPath, c.ExtraPath) {
		t.Errorf("读回 = %+v", got)
	}
	if strings.Contains(string(b), "runtime_sources") {
		t.Errorf("未配置 runtime_sources 时不应写出该段：\n%s", b)
	}
}

func TestConfigRuntimeSources(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "config.toml"), `
[runtime_sources]
default = "https://proxy.corp.example.com/cache/"
go = "official"
node = "https://npmmirror.com/mirrors/node/"
pnpm = "https://registry.npmmirror.com/"
fallback_to_official = true
`)
	cfg, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := toolchain.Sources{
		Default:            "https://proxy.corp.example.com/cache",
		Go:                 "official",
		Node:               "https://npmmirror.com/mirrors/node",
		Pnpm:               "https://registry.npmmirror.com",
		FallbackToOfficial: true,
	}
	if cfg.RuntimeSources != want {
		t.Fatalf("RuntimeSources = %+v，期望 %+v", cfg.RuntimeSources, want)
	}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	reloaded, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.RuntimeSources != want {
		t.Errorf("持久化后重新读取 = %+v，期望 %+v", reloaded.RuntimeSources, want)
	}

	badDir := t.TempDir()
	mustWrite(t, filepath.Join(badDir, "config.toml"), "[runtime_sources]\nnode = \"ftp://user:secretpw@mirror.example.com/node\"\n")
	_, err = LoadConfig(badDir)
	if err == nil || !strings.Contains(err.Error(), "[runtime_sources]") {
		t.Fatalf("LoadConfig = %v，期望 runtime_sources 校验错误", err)
	}
	if strings.Contains(err.Error(), "secretpw") {
		t.Errorf("错误暴露了密码：%v", err)
	}
}

func TestLoadConfigCacheDirPrecedence(t *testing.T) {
	dir := t.TempDir()
	envCache := filepath.Join(t.TempDir(), "env-cache")
	tomlCache := filepath.Join(t.TempDir(), "toml-cache")

	// 默认：无 config.toml 与无 KILN_CACHE_DIR 时回退到 Dir
	t.Setenv(CacheDirEnv, "")
	c, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if c.cacheDir() != dir || !c.sameCacheDir() || c.EffectiveCacheDir() != dir {
		t.Fatalf("默认 cacheDir = %q，期望 %q", c.cacheDir(), dir)
	}

	// 仅设置 KILN_CACHE_DIR：生效且 Save 不把环境变量写进 config.toml
	t.Setenv(CacheDirEnv, envCache)
	c, err = LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if c.cacheDir() != envCache || c.sameCacheDir() || c.CacheDir != "" {
		t.Fatalf("环境变量 cacheDir = %q (CacheDir=%q)，期望 %q", c.cacheDir(), c.CacheDir, envCache)
	}
	if err := c.Save(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "cache_dir") {
		t.Errorf("仅由环境变量指定时 Save 不应写出 cache_dir：\n%s", raw)
	}

	// config.toml 的 cache_dir 优先于 KILN_CACHE_DIR，且 Save 往返保持
	mustWrite(t, filepath.Join(dir, "config.toml"), "cache_dir = "+`"`+filepath.ToSlash(tomlCache)+`"`+"\n")
	c, err = LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if c.cacheDir() != tomlCache || c.CacheDir != tomlCache {
		t.Fatalf("config.toml 应优先于环境变量：cacheDir = %q，期望 %q", c.cacheDir(), tomlCache)
	}
	if err := c.Save(); err != nil {
		t.Fatal(err)
	}
	reloaded, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.CacheDir != tomlCache || reloaded.cacheDir() != tomlCache {
		t.Errorf("Save 往返后 cacheDir = %q，期望 %q", reloaded.cacheDir(), tomlCache)
	}

	// cache_dir 指向普通文件时报错
	notDir := filepath.Join(t.TempDir(), "not-a-dir")
	mustWrite(t, notDir, "x")
	t.Setenv(CacheDirEnv, notDir)
	if _, err := LoadConfig(t.TempDir()); err == nil || !strings.Contains(err.Error(), "cache_dir") {
		t.Errorf("cache_dir 为普通文件时应报错，实际 %v", err)
	}
}
