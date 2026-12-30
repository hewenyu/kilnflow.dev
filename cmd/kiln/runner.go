package main

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
	"github.com/hewenyu/kilnflow.dev/internal/bytesize"
)

const runnerUsage = `用法：kiln runner <子命令> [参数] [--json]

  runner token [--pool P] [--ttl 分钟]      生成 CI Runner 一次性注册令牌
  runner list [--state S] [--pool P]        CI Runner 列表（含弹性临时/Spot 标记与启动中的弹性实例）
  runner get NAME                           查看单台 CI Runner 详情、正在执行的任务与升级历史（别名 inspect）
  runner drain NAME | undrain NAME | revoke NAME | delete NAME
  runner cache NAME | runner cache purge NAME [--repo R] [--kind K ...] [--domain D] [--dry-run]
  runner upgrade [start|cancel|check|registry] ...
`

// runner 管理 Runner：token、list、get/inspect、drain、undrain、revoke、delete、cache、upgrade。
func (a *app) runner(ctx context.Context, args []string) error {
	sub, rest, err := a.splitSub(args)
	if err != nil {
		return err
	}
	switch sub {
	case "-h", "--help", "help":
		fmt.Fprint(a.stdout, runnerUsage)
		return nil
	case "token":
		return a.runnerToken(ctx, rest)
	case "list", "":
		return a.runnerList(ctx, rest)
	case "get", "inspect":
		return a.runnerGet(ctx, rest)
	case "cache":
		return a.runnerCache(ctx, rest)
	case "upgrade":
		return a.runnerUpgrade(ctx, rest)
	case "drain", "undrain":
		fs := newFlags("runner " + sub)
		pos, err := a.parse(fs, rest)
		if err != nil {
			return err
		}
		if err := exactArgs(pos, 1, "runner "+sub+" NAME"); err != nil {
			return err
		}
		cl, err := a.client()
		if err != nil {
			return err
		}
		if _, err := cl.DrainRunner(ctx, req(&apiv1.DrainRunnerRequest{Name: pos[0], Drain: sub == "drain"})); err != nil {
			return err
		}
		if a.jsonOutput {
			return a.writeJSON(map[string]any{"ok": true, "name": pos[0], "drain": sub == "drain"})
		}
		fmt.Fprintln(a.stdout, "已完成")
	case "revoke":
		fs := newFlags("runner revoke")
		pos, err := a.parse(fs, rest)
		if err != nil {
			return err
		}
		if err := exactArgs(pos, 1, "runner revoke NAME"); err != nil {
			return err
		}
		cl, err := a.client()
		if err != nil {
			return err
		}
		if _, err := cl.RevokeRunner(ctx, req(&apiv1.RevokeRunnerRequest{Name: pos[0]})); err != nil {
			return err
		}
		if a.jsonOutput {
			return a.writeJSON(map[string]any{"ok": true, "name": pos[0], "revoked": true})
		}
		fmt.Fprintln(a.stdout, "已吊销", pos[0])
	case "delete":
		fs := newFlags("runner delete")
		pos, err := a.parse(fs, rest)
		if err != nil {
			return err
		}
		if err := exactArgs(pos, 1, "runner delete NAME"); err != nil {
			return err
		}
		cl, err := a.client()
		if err != nil {
			return err
		}
		if _, err := cl.DeleteRunner(ctx, req(&apiv1.DeleteRunnerRequest{Name: pos[0]})); err != nil {
			return err
		}
		if a.jsonOutput {
			return a.writeJSON(map[string]any{"ok": true, "name": pos[0], "deleted": true})
		}
		fmt.Fprintln(a.stdout, "已删除", pos[0])
	default:
		return usageErrorf("未知的子命令 runner %s", sub)
	}
	return nil
}

func (a *app) runnerToken(ctx context.Context, args []string) error {
	fs := newFlags("runner token")
	pool := fs.String("pool", "", "pool，默认 default")
	ttl := int32Flag(fs, "ttl", 60, "有效期（分钟）")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := noExtraArgs(pos, "runner token [--pool P] [--ttl 分钟]"); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.CreateEnrollToken(ctx, req(&apiv1.CreateEnrollTokenRequest{Pool: *pool, TtlMinutes: *ttl}))
	if err != nil {
		return err
	}
	if a.jsonOutput {
		return a.writeJSON(map[string]any{
			"ok":         true,
			"token":      resp.Msg.Token,
			"expires_at": resp.Msg.ExpiresAt,
			"server":     a.server,
		})
	}
	fmt.Fprintf(a.stdout, "%s\n\n在 Runner 机器上执行（%s 前有效，只能使用一次）：\n  kiln-runner enroll --server %s --token %s\n"+
		"  kiln-runner service install\n", resp.Msg.Token, expiryText(time.Unix(resp.Msg.ExpiresAt, 0), time.Now()), a.server, resp.Msg.Token)
	return nil
}

// expiryText 返回到期时间的写法：与 now 同一天时只写时刻（15:04），否则带上日期（--ttl 超过一天时只写时刻会被误读为今天）。
func expiryText(exp, now time.Time) string {
	if y, m, d := exp.Date(); y == now.Year() && m == now.Month() && d == now.Day() {
		return exp.Format("15:04")
	}
	return exp.Format("2006-01-02 15:04")
}

func toRunnerJSON(r *apiv1.Runner) map[string]any {
	if r == nil {
		return nil
	}
	m := map[string]any{
		"id":                r.Id,
		"name":              r.Name,
		"pool":              r.Pool,
		"kind":              r.Kind,
		"platforms":         nonNilSlice(r.Platforms),
		"executors":         nonNilSlice(r.Executors),
		"version":           r.Version,
		"state":             r.State,
		"last_seen_at":      r.LastSeenAt,
		"running_jobs":      r.RunningJobs,
		"host_fingerprint":  r.HostFingerprint,
		"cache_bytes":       r.CacheBytes,
		"cache_reported_at": r.CacheReportedAt,
		"ephemeral":         r.Ephemeral,
		"spot":              r.Spot,
		"cloud_instance_id": r.CloudInstanceId,
		"archived_at":       r.ArchivedAt,
	}
	if r.Capacity != nil {
		m["capacity"] = r.Capacity
	}
	if r.Upgrade != nil {
		m["upgrade"] = r.Upgrade
	}
	return m
}

func (a *app) runnerList(ctx context.Context, args []string) error {
	fs := newFlags("runner list")
	state := fs.String("state", "", "按状态筛选（online | accepting | paused | busy | offline | revoked）")
	pool := fs.String("pool", "", "按 pool 筛选")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := noExtraArgs(pos, "runner list [--state S] [--pool P]"); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.ListRunners(ctx, req(&apiv1.ListRunnersRequest{State: *state, Pool: *pool}))
	if err != nil {
		return err
	}
	if a.jsonOutput {
		runners := make([]map[string]any, 0, len(resp.Msg.Runners))
		for _, r := range resp.Msg.Runners {
			runners = append(runners, toRunnerJSON(r))
		}
		booting := make([]map[string]any, 0, len(resp.Msg.BootingElastic))
		for _, b := range resp.Msg.BootingElastic {
			booting = append(booting, map[string]any{
				"id":            b.Id,
				"name":          b.Name,
				"template_name": b.TemplateName,
				"provider_kind": b.ProviderKind,
				"zone":          b.Zone,
				"state":         b.State,
				"spot":          b.Spot,
				"created_at":    b.CreatedAt,
			})
		}
		return a.writeJSON(map[string]any{
			"ok":              true,
			"runners":         runners,
			"booting_elastic": booting,
		})
	}
	rows := make([][]string, 0, len(resp.Msg.Runners))
	for _, r := range resp.Msg.Runners {
		spec, alloc := "-", "-"
		if c := r.Capacity; c != nil {
			spec = resources(c.Machine)
			if c.Nominal != nil {
				spec += "（套餐 " + resources(c.Nominal) + "）"
			}
			alloc = resources(c.Allocated) + " / " + resources(c.Allocatable)
		}
		cache := "-"
		if r.CacheReportedAt != 0 {
			cache = bytesize.Format(r.CacheBytes)
		}
		name := r.Name
		if r.Ephemeral {
			tag := "ephemeral"
			if r.Spot {
				tag = "spot"
			}
			name += " [" + tag + "]"
		}
		rows = append(rows, []string{
			name, r.State, r.Pool, strings.Join(r.Platforms, ","), strings.Join(r.Executors, ","), spec, alloc,
			strconv.Itoa(int(r.RunningJobs)), cache, r.Version, ago(r.LastSeenAt),
		})
	}
	a.table("名称\t状态\tpool\t平台\texecutor\t规格\t已分配 / 可分配\t运行中\t缓存\t版本\t最后在线", rows)
	if len(resp.Msg.BootingElastic) > 0 {
		fmt.Fprintln(a.stdout, "\n启动中的弹性实例：")
		brows := make([][]string, 0, len(resp.Msg.BootingElastic))
		for _, b := range resp.Msg.BootingElastic {
			brows = append(brows, []string{
				b.Name, b.State, b.TemplateName, b.ProviderKind, b.Zone, boolText(b.Spot, "spot", "按需"), ago(b.CreatedAt),
			})
		}
		a.table("实例\t状态\t模板\t云厂商\t区域\t计费\t创建", brows)
	}
	return nil
}

func (a *app) runnerGet(ctx context.Context, args []string) error {
	fs := newFlags("runner get")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs(pos, 1, "runner get NAME"); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.GetRunner(ctx, req(&apiv1.GetRunnerRequest{Name: pos[0]}))
	if err != nil {
		return err
	}
	m := resp.Msg
	if a.jsonOutput {
		jobs := make([]map[string]any, 0, len(m.RunningJobs))
		for _, j := range m.RunningJobs {
			jobs = append(jobs, map[string]any{
				"job_id":     j.JobId,
				"name":       j.Name,
				"run_id":     j.RunId,
				"workflow":   j.Workflow,
				"repo":       j.Repo,
				"started_at": j.StartedAt,
			})
		}
		return a.writeJSON(map[string]any{
			"ok":                       true,
			"runner":                   toRunnerJSON(m.Runner),
			"running_jobs":             jobs,
			"upgrade_history":          m.UpgradeHistory,
			"upgrade_registry":         m.UpgradeRegistry,
			"default_upgrade_registry": m.DefaultUpgradeRegistry,
		})
	}
	r := m.Runner
	fmt.Fprintf(a.stdout, "Runner：%s  状态：%s  pool：%s  版本：%s\n", r.Name, r.State, r.Pool, dashText(r.Version))
	fmt.Fprintf(a.stdout, "平台：%s  executor：%s  最后在线：%s\n",
		dashText(strings.Join(r.Platforms, ",")), dashText(strings.Join(r.Executors, ",")), ago(r.LastSeenAt))
	if r.Ephemeral || r.Spot || r.CloudInstanceId != 0 {
		fmt.Fprintf(a.stdout, "弹性：ephemeral=%v  spot=%v  cloud_instance_id=%d\n", r.Ephemeral, r.Spot, r.CloudInstanceId)
	}
	if r.ArchivedAt != 0 {
		fmt.Fprintf(a.stdout, "归档时间：%s\n", formatUnixShort(r.ArchivedAt))
	}
	if c := r.Capacity; c != nil {
		fmt.Fprintf(a.stdout, "容量：机器 %s，可分配 %s，已分配 %s，max_jobs=%d\n",
			resources(c.Machine), resources(c.Allocatable), resources(c.Allocated), c.MaxJobs)
		if c.Nominal != nil {
			fmt.Fprintf(a.stdout, "标称套餐：%s（仅非严格独占任务按标称匹配）\n", resources(c.Nominal))
		}
	}
	if len(r.HostFingerprint) > 0 {
		pairs := make([]string, 0, len(r.HostFingerprint))
		for _, k := range slices.Sorted(maps.Keys(r.HostFingerprint)) {
			pairs = append(pairs, k+"="+r.HostFingerprint[k])
		}
		fmt.Fprintf(a.stdout, "主机指纹：%s\n", strings.Join(pairs, ", "))
	}
	fmt.Fprintf(a.stdout, "升级 registry：%s\n", dashText(m.UpgradeRegistry))
	if len(m.RunningJobs) > 0 {
		fmt.Fprintln(a.stdout, "\n正在执行的任务：")
		rows := make([][]string, 0, len(m.RunningJobs))
		for _, j := range m.RunningJobs {
			rows = append(rows, []string{
				"#" + strconv.FormatInt(j.JobId, 10), j.Name, "#" + strconv.FormatInt(j.RunId, 10), j.Repo, j.Workflow, ago(j.StartedAt),
			})
		}
		a.table("JOB\t名称\tRUN\t仓库\tworkflow\t开始", rows)
	}
	if len(m.UpgradeHistory) > 0 {
		fmt.Fprintln(a.stdout, "\n升级历史：")
		rows := make([][]string, 0, len(m.UpgradeHistory))
		for _, u := range m.UpgradeHistory {
			rows = append(rows, []string{
				"#" + strconv.FormatInt(u.Id, 10), u.FromVersion + " -> " + u.Version, u.State, u.Actor, formatUnixShort(u.CreatedAt), truncate(u.Error, 60),
			})
		}
		a.table("ID\t版本\t状态\t发起人\t时间\t错误", rows)
	}
	return nil
}

// resources 返回"2 核 / 1.9 GiB"这样的写法；nil 为 "-"。
func resources(r *apiv1.ResourceAmount) string {
	if r == nil {
		return "-"
	}
	cpu := strconv.FormatFloat(r.Cpu, 'f', -1, 64)
	if r.Cpu != math.Trunc(r.Cpu) {
		cpu = strconv.FormatFloat(r.Cpu, 'f', 2, 64)
	}
	return cpu + " 核 / " + bytesize.Format(r.MemoryBytes)
}

// purgeStateDone 是清理请求（runner_cache_purges.state）已由 Runner 执行完毕的状态。
const purgeStateDone = "done"

// runnerCache 显示 Runner 的缓存清单（kiln runner cache NAME），或清理（kiln runner cache purge NAME ...）。
func (a *app) runnerCache(ctx context.Context, args []string) error {
	sub, rest, err := a.splitSub(args)
	if err != nil {
		return err
	}
	if sub == "purge" {
		return a.runnerCachePurge(ctx, rest)
	}
	pos, err := a.parse(newFlags("runner cache"), args)
	if err != nil {
		return err
	}
	if err := exactArgs(pos, 1, "runner cache NAME"); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.GetRunnerCache(ctx, req(&apiv1.GetRunnerCacheRequest{Name: pos[0]}))
	if err != nil {
		return err
	}
	m := resp.Msg
	if a.jsonOutput {
		return a.writeJSON(map[string]any{
			"ok":               true,
			"name":             pos[0],
			"generated_at":     m.GeneratedAt,
			"entries":          m.Entries,
			"disk_total_bytes": m.DiskTotalBytes,
			"disk_free_bytes":  m.DiskFreeBytes,
			"gc_at":            m.GcAt,
			"gc_removed":       m.GcRemoved,
			"gc_removed_bytes": m.GcRemovedBytes,
			"gc_failures":      m.GcFailures,
			"purges":           m.Purges,
		})
	}
	if m.GeneratedAt == 0 {
		fmt.Fprintf(a.stdout, "%s 还没有上报缓存清单（需要新版 kiln-runner）\n", pos[0])
	} else {
		a.cacheTable(m.Entries)
		fmt.Fprintf(a.stdout, "\n清单时间 %s", time.Unix(m.GeneratedAt, 0).Format(time.DateTime))
		if m.DiskTotalBytes > 0 {
			fmt.Fprintf(a.stdout, "；磁盘 %s，可用 %s", bytesize.Format(m.DiskTotalBytes), bytesize.Format(m.DiskFreeBytes))
		}
		fmt.Fprintln(a.stdout)
	}
	if m.GcAt != 0 {
		fmt.Fprintf(a.stdout, "上一次清理 %s：删除 %d 个对象（%s），失败 %d 个\n", time.Unix(m.GcAt, 0).Format(time.DateTime),
			m.GcRemoved, bytesize.Format(m.GcRemovedBytes), len(m.GcFailures))
		for _, f := range m.GcFailures {
			fmt.Fprintf(a.stdout, "  失败 [%s] %s：%s\n", f.Kind, f.Path, f.Error)
		}
	}
	if len(m.Purges) > 0 {
		fmt.Fprintln(a.stdout, "\n清理请求：")
		rows := make([][]string, 0, len(m.Purges))
		for _, p := range m.Purges {
			result := "等待 Runner 空闲后执行"
			if p.State == purgeStateDone {
				result = fmt.Sprintf("删除 %d 个（%s），失败 %d 个", p.Removed, bytesize.Format(p.RemovedBytes), len(p.Failures))
			}
			rows = append(rows, []string{
				"#" + strconv.FormatInt(p.Id, 10), dashText(p.Repo), dashText(strings.Join(p.Kinds, ",")), dashText(p.Domain),
				p.Actor, ago(p.CreatedAt), result,
			})
		}
		a.table("ID\t仓库\t类别\t执行身份\t发起人\t时间\t结果", rows)
	}
	return nil
}

// cacheTable 输出缓存清单。
func (a *app) cacheTable(entries []*apiv1.RunnerCacheEntry) {
	rows := make([][]string, 0, len(entries))
	var total int64
	for _, e := range entries {
		repo := e.Repo
		if repo == "" && e.RepoId != 0 {
			repo = "#" + strconv.FormatInt(e.RepoId, 10)
		}
		exp := "-"
		if e.ExpiresAt != 0 {
			exp = time.Unix(e.ExpiresAt, 0).Format(time.DateTime)
		}
		rows = append(rows, []string{e.Kind, dashText(repo), dashText(e.Platform), dashText(e.Domain), e.Name, bytesize.Format(e.SizeBytes), ago(e.LastUsedAt), exp})
		total += e.SizeBytes
	}
	a.table("类别\t仓库\t平台\t执行身份\t名称\t大小\t最后使用\t到期", rows)
	fmt.Fprintf(a.stdout, "共 %d 项，%s\n", len(entries), bytesize.Format(total))
}

func dashText(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// runnerCachePurge 预览并发起缓存清理；--dry-run 时只预览。
func (a *app) runnerCachePurge(ctx context.Context, args []string) error {
	fs := newFlags("runner cache purge")
	repo := fs.String("repo", "", "只清理这个仓库（owner/name）的 toolcache、git 镜像和工作区")
	var kinds multi
	fs.Var(&kinds, "kind", "类别（toolcache、runtime、git、cas、buildkit、work、image、legacy），可重复；默认全部")
	domain := fs.String("domain", "", "toolcache 的执行身份（host、oci-root…）")
	dry := fs.Bool("dry-run", false, "只预览，不清理")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs(pos, 1, "runner cache purge NAME [--repo R] [--kind K ...] [--domain D] [--dry-run]"); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.PurgeRunnerCache(ctx, req(&apiv1.PurgeRunnerCacheRequest{Name: pos[0], Repo: *repo, Kinds: kinds, Domain: *domain, DryRun: *dry}))
	if err != nil {
		return err
	}
	m := resp.Msg
	if a.jsonOutput {
		return a.writeJSON(map[string]any{
			"ok":              true,
			"name":            pos[0],
			"dry_run":         *dry,
			"matched":         m.Matched,
			"matched_bytes":   m.MatchedBytes,
			"retained_shared": m.RetainedShared,
			"purge_id":        m.PurgeId,
			"notes":           nonNilSlice(m.Notes),
		})
	}
	fmt.Fprintf(a.stdout, "范围内的缓存（%s）：\n", bytesize.Format(m.MatchedBytes))
	a.cacheTable(m.Matched)
	if len(m.RetainedShared) > 0 {
		fmt.Fprintln(a.stdout, "\n继续保留的共享缓存：")
		a.cacheTable(m.RetainedShared)
	}
	for _, n := range m.Notes {
		fmt.Fprintln(a.stdout, "说明：", n)
	}
	if m.PurgeId != 0 {
		fmt.Fprintf(a.stdout, "已发起清理请求 #%d；用 kiln runner cache %s 查看结果\n", m.PurgeId, pos[0])
	} else {
		fmt.Fprintln(a.stdout, "只是预览，没有清理（去掉 --dry-run 执行）")
	}
	return nil
}
