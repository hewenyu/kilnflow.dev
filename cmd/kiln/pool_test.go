package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
)

func TestPoolCommands(t *testing.T) {
	const secret = "-----BEGIN PRIVATE KEY----- do-not-print-me"
	cfg, f, _ := loggedIn(t)
	dir := t.TempDir()
	configFile, credFile := filepath.Join(dir, "pool.json"), filepath.Join(dir, "key.json")
	if err := os.WriteFile(configFile, []byte(`{"project":"p"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credFile, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	f.reply("SetManagedPool", &apiv1.SetManagedPoolResponse{Pool: &apiv1.ManagedPool{Key: "cloud", Provider: "gcp-cloudbuild"}})
	got := runApp(t, cfg, "", "pool", "set", "--key", "cloud", "--provider", "gcp-cloudbuild", "--platform", "linux/amd64", "--cpu", "2",
		"--memory", "8Gi", "--max-concurrent", "3", "--monthly-minutes", "2500", "--capability", "services, effects",
		"--config", configFile, "--credential", credFile)
	if got.code != exitOK {
		t.Fatalf("退出码 = %d，stderr = %q", got.code, got.stderr)
	}
	wantRequest(t, f, "SetManagedPool", &apiv1.SetManagedPoolRequest{Credential: []byte(secret), Pool: &apiv1.ManagedPool{
		Key: "cloud", Provider: "gcp-cloudbuild", Enabled: true, Platforms: []string{"linux/amd64"}, Capabilities: []string{"services", "effects"},
		Cpu: 2, MemoryBytes: 8 << 30, MaxConcurrent: 3, MonthlyMinutes: 2500, Config: `{"project":"p"}`,
	}})
	wantLines(t, got.stdout, "已保存托管池 cloud（gcp-cloudbuild，可用）")
	if strings.Contains(got.stdout+got.stderr, "do-not-print-me") {
		t.Errorf("输出中出现了凭据：%q %q", got.stdout, got.stderr)
	}

	f.reply("ListManagedPools", &apiv1.ListManagedPoolsResponse{Providers: []string{"gcp-cloudbuild"}, Pools: []*apiv1.ManagedPool{
		{
			Key: "cloud", Provider: "gcp-cloudbuild", Platforms: []string{"linux/amd64"}, Cpu: 2, MemoryBytes: 8 << 30, MaxConcurrent: 3,
			MonthlyMinutes: 2500, UsedSeconds: 125 * 60,
		},
		{
			Key: "spare", Provider: "gcp-cloudbuild", Platforms: []string{"linux/amd64"}, Cpu: 2, MemoryBytes: 8 << 30, MaxConcurrent: 1,
			UsedSeconds: 59, Unavailable: "托管池 spare 已停用",
		},
	}})
	got = runApp(t, cfg, "", "pool", "list")
	if got.code != exitOK {
		t.Fatalf("退出码 = %d，stderr = %q", got.code, got.stderr)
	}
	wantLines(t, got.stdout,
		"名称 Provider 平台 规格 并发 本月用量 状态",
		"cloud gcp-cloudbuild linux/amd64 2 核 / 8.0 GiB 3 125 / 2500 分钟 可用",
		"spare gcp-cloudbuild linux/amd64 2 核 / 8.0 GiB 1 0 分钟 托管池 spare 已停用",
		"支持的 Provider： gcp-cloudbuild")

	got = runApp(t, cfg, "", "pool", "delete", "--key", "cloud")
	if got.code != exitOK {
		t.Fatalf("退出码 = %d，stderr = %q", got.code, got.stderr)
	}
	wantRequest(t, f, "DeleteManagedPool", &apiv1.DeleteManagedPoolRequest{Key: "cloud"})
}

// TestPoolSetKeepsCredential：不给 --credential 时请求里没有凭据（Server 保留已有的），--disabled 保存为停用。
func TestPoolSetKeepsCredential(t *testing.T) {
	cfg, f, _ := loggedIn(t)
	configFile := filepath.Join(t.TempDir(), "pool.json")
	if err := os.WriteFile(configFile, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f.reply("SetManagedPool", &apiv1.SetManagedPoolResponse{Pool: &apiv1.ManagedPool{Key: "cloud", Unavailable: "托管池 cloud 已停用"}})
	got := runApp(t, cfg, "", "pool", "set", "--key", "cloud", "--provider", "p", "--platform", "linux/amd64,linux/arm64", "--cpu", "0.5",
		"--memory", "512Mi", "--max-concurrent", "1", "--config", configFile, "--disabled")
	if got.code != exitOK {
		t.Fatalf("退出码 = %d，stderr = %q", got.code, got.stderr)
	}
	wantRequest(t, f, "SetManagedPool", &apiv1.SetManagedPoolRequest{Pool: &apiv1.ManagedPool{
		Key: "cloud", Provider: "p", Platforms: []string{"linux/amd64", "linux/arm64"}, Cpu: 0.5, MemoryBytes: 512 << 20, MaxConcurrent: 1, Config: `{}`,
	}})
}

// poolSetArgs 返回一条完整、有效的 pool set 命令，再追加 extra（后给的同名参数覆盖前面的）。
func poolSetArgs(extra ...string) []string {
	return append([]string{
		"pool", "set", "--key", "k", "--provider", "p", "--platform", "linux/amd64", "--cpu", "1", "--memory", "1Gi",
		"--max-concurrent", "1", "--config", "pool.json",
	}, extra...)
}

func TestPoolUsage(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"set 缺少参数", []string{"pool", "set", "--key", "k"}, "kiln pool set --key K"},
		{"set 内存写错", []string{"pool", "set", "--key", "k", "--provider", "p", "--platform", "linux/amd64", "--cpu", "1", "--memory", "lots", "--max-concurrent", "1", "--config", "x"}, "--memory"},
		{"预算超出 int32（会绕回成 0，即不限额）", poolSetArgs("--monthly-minutes", "4294967296"), "--monthly-minutes"},
		{"预算为负数", poolSetArgs("--monthly-minutes", "-4294967296"), "--monthly-minutes"},
		{"预算刚超过上限", poolSetArgs("--monthly-minutes", "2147483648"), "--monthly-minutes"},
		{"并发上限超出 int32（会绕回成别的正数）", poolSetArgs("--max-concurrent", "4294967298"), "--max-concurrent"},
		{"set 布尔参数误用空格传值", poolSetArgs("--disabled", "false"), "--disabled=false"},
		{"set 多余位置参数", poolSetArgs("extra"), "多余参数"},
		{"delete 缺少 key", []string{"pool", "delete"}, "kiln pool delete --key K"},
		{"delete 传入 set 专有参数", []string{"pool", "delete", "--key", "cloud", "--disabled", "false"}, "disabled"},
		{"delete 多余位置参数", []string{"pool", "delete", "--key", "cloud", "extra"}, "多余参数"},
		{"list 传入未知参数", []string{"pool", "list", "--key", "cloud"}, "key"},
		{"list 多余位置参数", []string{"pool", "list", "extra"}, "多余参数"},
		{"未知子命令", []string{"pool", "show"}, "kiln pool set|list|delete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, f, _ := loggedIn(t)
			got := runApp(t, cfg, "", tc.args...)
			if got.code != exitUsage || !strings.Contains(got.stderr, tc.want) {
				t.Errorf("退出码 %d，stderr %q，期望用法错误且包含 %q", got.code, got.stderr, tc.want)
			}
			if len(f.requests("SetManagedPool"))+len(f.requests("DeleteManagedPool"))+len(f.requests("ListManagedPools")) != 0 {
				t.Error("不应发出请求")
			}
		})
	}
}

// TestPoolSetIntBounds：int32 能表示的最大值原样送出（范围检查不误伤合法的值）。
func TestPoolSetIntBounds(t *testing.T) {
	cfg, f, _ := loggedIn(t)
	configFile := filepath.Join(t.TempDir(), "pool.json")
	if err := os.WriteFile(configFile, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f.reply("SetManagedPool", &apiv1.SetManagedPoolResponse{Pool: &apiv1.ManagedPool{Key: "k"}})
	got := runApp(t, cfg, "", poolSetArgs("--config", configFile, "--monthly-minutes", "2147483647", "--max-concurrent", "2147483647")...)
	if got.code != exitOK {
		t.Fatalf("退出码 = %d，stderr = %q", got.code, got.stderr)
	}
	wantRequest(t, f, "SetManagedPool", &apiv1.SetManagedPoolRequest{Pool: &apiv1.ManagedPool{
		Key: "k", Provider: "p", Enabled: true, Platforms: []string{"linux/amd64"}, Cpu: 1, MemoryBytes: 1 << 30,
		MaxConcurrent: 2147483647, MonthlyMinutes: 2147483647, Config: `{}`,
	}})
}

// TestPoolSetEmptyCredentialRejected：显式传入零字节的 --credential 文件时应在发 RPC 前报错，
// 不能静默发送空字节串被 Server 解释为保留旧凭据。
func TestPoolSetEmptyCredentialRejected(t *testing.T) {
	cfg, f, _ := loggedIn(t)
	dir := t.TempDir()
	configFile, emptyCred := filepath.Join(dir, "pool.json"), filepath.Join(dir, "empty.json")
	if err := os.WriteFile(configFile, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(emptyCred, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got := runApp(t, cfg, "", poolSetArgs("--config", configFile, "--credential", emptyCred)...)
	if got.code != exitUsage || !strings.Contains(got.stderr, "--credential 文件为空") {
		t.Fatalf("显式空凭据文件应返回用法错误：code=%d stderr=%q", got.code, got.stderr)
	}
	if n := len(f.requests("SetManagedPool")); n != 0 {
		t.Fatalf("不应发出 SetManagedPool 请求，实际 %d 次", n)
	}
}
