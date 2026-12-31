package workflow

import "testing"

func TestValidToolCacheName(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		want bool
	}{
		{"gomod", true},
		{"pnpm-store", true},
		{"Go1.22_cache", true},
		{"", false},
		{".", false},
		{"..", false},
		{"a..b", false},
		{".hidden", false},
		{"-x", false},
		{"a/b", false},
		{`a\b`, false},
		{"a:b", false},
		{"a b", false},
		{"a\nb", false},
		{string(make([]byte, 65)), false},
	}
	for _, c := range cases {
		if got := ValidToolCacheName(c.name); got != c.want {
			t.Errorf("ValidToolCacheName(%q) = %v，期望 %v", c.name, got, c.want)
		}
	}
}

func TestValidToolCacheEnv(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		want bool
	}{
		// 本仓库 workflow 中使用的合法配置。
		{"GOCACHE", true},
		{"GOMODCACHE", true},
		{"PNPM_STORE_DIR", true},
		{"PNPM_CONFIG_STORE_DIR", true},
		{"npm_config_store_dir", true},
		{"CCACHE_DIR", true},
		{"SCCACHE_DIR", true},
		{"VCPKG_DEFAULT_BINARY_CACHE", true},
		{"CPM_SOURCE_CACHE", true},
		{"_X", true},
		{"", false},
		{"1A", false},
		{"INCLUDE", false},
		{"LIB", false},
		{"LIBPATH", false},
		{"CL", false},
		{"_CL_", false},
		{"LINK", false},
		{"_LINK_", false},
		{"CommonProgramFiles", false},
		{"ProgramW6432", false},
		{"A-B", false},
		{"__X", false},
		// 会被 Runner 用于自身运行或影响后续任务的变量。
		{"PATH", false},
		{"path", false},
		{"Path", false},
		{"HOME", false},
		{"home", false},
		{"TMPDIR", false},
		{"LD_PRELOAD", false},
		{"ld_preload", false},
		{"LD_LIBRARY_PATH", false},
		{"LD_AUDIT", false}, // LD_ 前缀整类禁止（与 parse.go 的报错文案一致）
		{"DYLD_INSERT_LIBRARIES", false},
		{"dyld_insert_libraries", false},
		{"GIT_CONFIG_GLOBAL", false},
		{"git_config_global", false},
		{"KILN_WORKSPACE", false},
		{"kiln_workspace", false},
		{"PATHEXT", false},
		{"COMSPEC", false},
		{"comspec", false},
		{"SYSTEMROOT", false},
		{"SYSTEMDRIVE", false},
		{"WINDIR", false},
		{"TEMP", false},
		{"Temp", false},
		{"TMP", false},
		{"USERPROFILE", false},
		{"APPDATA", false},
		{"LOCALAPPDATA", false},
		{"HOMEDRIVE", false},
		{"HOMEPATH", false},
		{"PROGRAMFILES", false},
		{"PROGRAMFILES(X86)", false},
		{"PROGRAMDATA", false},
	}
	for _, c := range cases {
		if got := ValidToolCacheEnv(c.name); got != c.want {
			t.Errorf("ValidToolCacheEnv(%q) = %v，期望 %v", c.name, got, c.want)
		}
	}
}
