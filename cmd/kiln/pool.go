package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
	"github.com/hewenyu/kilnflow.dev/internal/bytesize"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

const (
	poolSetUsage    = "用法：kiln pool set --key K --provider P --platform linux/amd64 --cpu N --memory 8Gi --max-concurrent N --config FILE [--credential FILE] [--capability services,effects] [--monthly-minutes N] [--disabled]"
	poolDeleteUsage = "用法：kiln pool delete --key K"
	secondsPerMin   = 60
)

// pool 管理托管池（docs/spec/11-ci-managed.md）：set 整体覆盖一个池（--credential 不给时保留已有的凭据）、list、delete。
// Provider 的配置和平台凭据从文件读取，不出现在命令行里。
func (a *app) pool(ctx context.Context, args []string) error {
	sub, rest := splitSub(args)
	switch sub {
	case "set":
		return a.poolSet(ctx, rest)
	case "delete":
		return a.poolDelete(ctx, rest)
	case "list", "":
		return a.poolList(ctx, rest)
	default:
		return usageErrorf("用法：kiln pool set|list|delete")
	}
}

func rejectExtraPoolArgs(pos []string, boolFlagHint bool) error {
	if len(pos) == 0 {
		return nil
	}
	if boolFlagHint && (pos[0] == "true" || pos[0] == "false") {
		return usageErrorf("多余参数 %q（布尔参数请使用 --disabled=%s）", pos[0], pos[0])
	}
	return usageErrorf("多余参数：%s", strings.Join(pos, " "))
}

func (a *app) poolSet(ctx context.Context, rest []string) error {
	fs := newFlags("pool set")
	key := fs.String("key", "", "池的名称（workflow 的 pool: 能指向它）")
	provider := fs.String("provider", "", "Provider，如 gcp-cloudbuild")
	platform := fs.String("platform", "", "平台，逗号分隔，如 linux/amd64")
	capability := fs.String("capability", "", "能力，逗号分隔：buildkit、services、effects")
	cpu := fs.Float64("cpu", 0, "一个执行槽的 CPU 核数")
	memory := fs.String("memory", "", "一个执行槽的内存，如 8Gi")
	maxConcurrent := fs.Int("max-concurrent", 0, "同时执行的上限")
	monthly := fs.Int("monthly-minutes", 0, "每个自然月可用的执行分钟数（0 表示不限）")
	disabled := fs.Bool("disabled", false, "保存为停用")
	configFile := fs.String("config", "", "Provider 配置（JSON 文件）")
	credentialFile := fs.String("credential", "", "平台凭据文件（不给时保留已有的）")
	pos, err := a.parse(fs, rest)
	if err != nil {
		return err
	}
	if err := rejectExtraPoolArgs(pos, *disabled); err != nil {
		return err
	}
	if *key == "" || *provider == "" || *platform == "" || *cpu <= 0 || *memory == "" || *maxConcurrent <= 0 || *configFile == "" {
		return usageErrorf("%s", poolSetUsage)
	}
	// 请求里这两个字段是 int32：超出范围的值转换时会绕回（例如变成 0，即不限额），Server 看不出来
	if *maxConcurrent > math.MaxInt32 {
		return usageErrorf("--max-concurrent 不能超过 %d", math.MaxInt32)
	}
	if *monthly < 0 || *monthly > math.MaxInt32 {
		return usageErrorf("--monthly-minutes 应在 0 到 %d 之间（0 表示不限）", math.MaxInt32)
	}
	mem, err := workflow.ParseMemory(*memory)
	if err != nil {
		return usageErrorf("--memory：%v", err)
	}
	config, err := readSmallFile(*configFile)
	if err != nil {
		return err
	}
	var cred []byte
	if *credentialFile != "" {
		if cred, err = readSmallFile(*credentialFile); err != nil {
			return err
		}
		if len(cred) == 0 {
			return usageErrorf("--credential 文件为空：%s（如要保留已有凭据请省略 --credential）", *credentialFile)
		}
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.SetManagedPool(ctx, req(&apiv1.SetManagedPoolRequest{Credential: cred, Pool: &apiv1.ManagedPool{
		Key: *key, Provider: *provider, Enabled: !*disabled, Platforms: splitList(*platform), Capabilities: splitList(*capability),
		Cpu: *cpu, MemoryBytes: mem, MaxConcurrent: int32(*maxConcurrent), MonthlyMinutes: int32(*monthly),
		Config: string(config),
	}}))
	if err != nil {
		return err
	}
	p := resp.Msg.GetPool()
	fmt.Fprintf(a.stdout, "已保存托管池 %s（%s，%s）\n", p.GetKey(), p.GetProvider(), poolStatus(p))
	return nil
}

func (a *app) poolDelete(ctx context.Context, rest []string) error {
	fs := newFlags("pool delete")
	key := fs.String("key", "", "池的名称（workflow 的 pool: 能指向它）")
	pos, err := a.parse(fs, rest)
	if err != nil {
		return err
	}
	if err := rejectExtraPoolArgs(pos, false); err != nil {
		return err
	}
	if *key == "" {
		return usageErrorf("%s", poolDeleteUsage)
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	if _, err := cl.DeleteManagedPool(ctx, req(&apiv1.DeleteManagedPoolRequest{Key: *key})); err != nil {
		return err
	}
	fmt.Fprintln(a.stdout, "已删除托管池", *key)
	return nil
}

func (a *app) poolList(ctx context.Context, rest []string) error {
	pos, err := a.parse(newFlags("pool list"), rest)
	if err != nil {
		return err
	}
	if err := rejectExtraPoolArgs(pos, false); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.ListManagedPools(ctx, req(&apiv1.ListManagedPoolsRequest{}))
	if err != nil {
		return err
	}
	rows := make([][]string, 0, len(resp.Msg.Pools))
	for _, p := range resp.Msg.Pools {
		rows = append(rows, []string{
			p.Key, p.Provider, strings.Join(p.Platforms, ","), fmt.Sprintf("%g 核 / %s", p.Cpu, bytesize.Format(p.MemoryBytes)),
			strconv.Itoa(int(p.MaxConcurrent)), poolUsage(p), poolStatus(p),
		})
	}
	a.table("名称\tProvider\t平台\t规格\t并发\t本月用量\t状态", rows)
	fmt.Fprintln(a.stdout, "支持的 Provider：", strings.Join(resp.Msg.Providers, "、"))
	return nil
}

func poolStatus(p *apiv1.ManagedPool) string {
	if p.GetUnavailable() == "" {
		return "可用"
	}
	return p.GetUnavailable()
}

func poolUsage(p *apiv1.ManagedPool) string {
	used := strconv.Itoa(int(p.GetUsedSeconds() / secondsPerMin))
	if p.GetMonthlyMinutes() == 0 {
		return used + " 分钟"
	}
	return fmt.Sprintf("%s / %d 分钟", used, p.GetMonthlyMinutes())
}

func splitList(s string) []string {
	var out []string
	for part := range strings.SplitSeq(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// readSmallFile 读取配置或凭据文件（不超过 maxSecretSize）。
func readSmallFile(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("读取 %s：%w", path, err)
	}
	if info.Size() > maxSecretSize {
		return nil, usageErrorf("%s 超过 %d 字节", path, maxSecretSize)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 %s：%w", path, err)
	}
	return b, nil
}
