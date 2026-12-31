// Package scheduler 是 CI 的调度核心（PLAN #32、PLAN #14）：Native Runner（含常驻与弹性临时 Runner）经唯一原子领取入口
// 从 pending 队列中按硬约束选出单个 job。
//
// 本包分两部分：
//   - 核心（core.go）：与协议、数据库无关的资源模型（Requirements、NativeRunner、Snapshot）、匹配、择优、
//     等待原因和选择器（Selector）；
//   - 领取（reserve.go）：Reserver 在一个事务中锁 Runner 行、翻页取候选、锁仓库配额、读快照、调用核心、写 attempt。
//
// 本包不依赖任何 Runner 协议（runner.v1）和云 SDK（internal/archtest 检查）；协议相关的部分（生成 JobSpec）
// 由触发方以 Prepare 回调传入。
package scheduler

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

const maxReasonResources = 5

// CapEffects 表示执行有副作用 job 的能力：常驻与非 Spot 临时 Runner 具备，Spot Runner 因可能被云平台抢占而不具备。
const CapEffects = "effects"

// Requirements 是一个 job 对执行资源的要求：只包含会让某种 Runner 接不了的需求（PLAN #32.5）。调度时由 cistore.Job 计算，不落库；
// 核心判断（mismatch）和候选 SQL 的预过滤参数都由它与 Runner 的 accepts 得出，预过滤不会排除核心会接受的 job（I7）。
type Requirements struct {
	Platform string
	Executor workflow.ExecutorKind
	// Pool 为空表示任何 pool 都可以。
	Pool      string
	Resources store.Resources
	// Caps 是需要的能力（workflow.CapBuildkit、workflow.CapSigning、workflow.CapMSVC、CapEffects），按这个顺序。
	Caps []string
	// StrictResources 表示要求按实测可用容量逐字节严格匹配，不走弹性机标称套餐语义。
	StrictResources bool
}

// RequirementsOf 计算 job 的 Requirements。
func RequirementsOf(j *cistore.Job) Requirements {
	r := Requirements{
		Platform:        j.Platform,
		Executor:        j.Executor,
		Pool:            j.Spec.Pool,
		Resources:       store.Resources{CPU: j.Spec.CPU, Memory: j.Spec.MemoryBytes},
		StrictResources: j.Spec.ResourcesStrict,
	}
	for _, c := range []struct {
		need bool
		cap  string
	}{
		{j.Spec.BuildkitImage != "", workflow.CapBuildkit},
		{j.Spec.Signing != nil, workflow.CapSigning},
		{j.Spec.MSVC != nil, workflow.CapMSVC},
		{j.Effects, CapEffects},
	} {
		if c.need {
			r.Caps = append(r.Caps, c.cap)
		}
	}
	return r
}

type accepts struct {
	label     string
	pool      string
	platforms []string
	executors []string
	native    string
	caps      map[string]bool
	lacks     func(capability string) string
}

func (a *accepts) mismatch(req Requirements) string {
	if req.Pool != "" && req.Pool != a.pool {
		return fmt.Sprintf("只允许在 pool %s 上执行", req.Pool)
	}
	if !slices.Contains(a.platforms, req.Platform) || !slices.Contains(a.executors, string(req.Executor)) {
		return fmt.Sprintf("%s 不能用 %s 执行 %s", a.label, req.Executor, req.Platform)
	}
	if (req.Executor == workflow.ExecutorHost && req.Platform != a.native) || (req.Executor == workflow.ExecutorOCI && !strings.HasPrefix(req.Platform, "linux/")) {
		return fmt.Sprintf("%s 不能用 %s 执行 %s", a.label, req.Executor, req.Platform)
	}
	for _, c := range req.Caps {
		if !a.caps[c] {
			return a.lacks(c)
		}
	}
	return ""
}

// NativeRunner 是调度时的一台 Native Runner（来自 runners JOIN ci_runners）：单机单任务模型下的能力、容量和在途计数。
type NativeRunner struct {
	ID        int64
	Name      string
	Pool      string
	Drain     bool
	Online    bool
	Ephemeral bool
	Spot      bool
	Platforms []string
	Executors []string
	// Cap 为 nil 表示旧版 Runner 没有上报容量，这时用 LegacyFree（没有上报时为 nil，不按资源判断）。
	Cap        *store.RunnerCapacity
	LegacyFree *store.Resources
	Running    int
}

// Label 返回写在原因中的 Runner 名。
func (f *NativeRunner) Label() string { return "Runner " + f.Name }

func (f *NativeRunner) native() string {
	if len(f.Platforms) == 0 {
		return ""
	}
	return f.Platforms[0]
}

func (f *NativeRunner) accepts() *accepts {
	return &accepts{
		label: f.Label(), pool: f.Pool, platforms: f.Platforms, executors: f.Executors, native: f.native(),
		caps: map[string]bool{
			workflow.CapBuildkit: slices.Contains(f.Executors, workflow.CapBuildkit),
			workflow.CapSigning:  slices.Contains(f.Executors, workflow.CapSigning),
			workflow.CapMSVC:     slices.Contains(f.Executors, workflow.CapMSVC),
			CapEffects:           !f.Spot,
		},
		lacks: func(c string) string {
			switch c {
			case workflow.CapBuildkit:
				return fmt.Sprintf("Runner %s 没有开启 buildkit（在 config.toml 中设置 buildkit = true）", f.Name)
			case workflow.CapSigning:
				return fmt.Sprintf("Runner %s 不支持 signing（需要 macOS 上 v0.1.17 及以上的 kiln-runner）", f.Name)
			case workflow.CapMSVC:
				return fmt.Sprintf("Runner %s 不支持 msvc（需要安装了 Visual Studio C++ Build Tools 的 Windows kiln-runner）", f.Name)
			case CapEffects:
				return fmt.Sprintf("Spot Runner %s 不执行声明了 effects 的 job（可能被云平台抢占）", f.Name)
			}
			return fmt.Sprintf("Runner %s 不支持 %s", f.Name, c)
		},
	}
}

// Mismatch 检查 pool、executor/平台和能力，返回不能执行的原因（空表示可以）。
func (f *NativeRunner) Mismatch(req Requirements) string { return f.accepts().mismatch(req) }

func (f *NativeRunner) effectiveCapacity(req Requirements) store.Resources {
	if f.Cap != nil {
		c, _ := f.Cap.MatchCapacity(string(req.Executor), f.Ephemeral, req.StrictResources)
		return c
	}
	if f.LegacyFree != nil {
		return *f.LegacyFree
	}
	return store.Resources{}
}

// Fits 判断空闲状态下能否放下 req。
func (f *NativeRunner) Fits(req Requirements) bool {
	if f.Running > 0 {
		return false
	}
	if f.Cap != nil {
		matchCap, _ := f.Cap.MatchCapacity(string(req.Executor), f.Ephemeral, req.StrictResources)
		return matchCap.Covers(req.Resources)
	}
	if f.LegacyFree != nil {
		return f.LegacyFree.Covers(req.Resources)
	}
	return true
}

// AcceptsNow 判断 Native Runner 当前即可接受 req（在线、未暂停、空闲且能力与容量满足）。
func (f *NativeRunner) AcceptsNow(req Requirements) bool {
	return f.Online && !f.Drain && f.Running == 0 && f.Mismatch(req) == "" && f.Fits(req)
}

// Add 记入一个在途任务。
func (f *NativeRunner) Add(Requirements) {
	f.Running++
}

// OutranksNative 判断 Native Runner a 按空闲机择优规则严格优于 b（满足严格弱序）：
// 常驻 > 按需弹性 > Spot；常驻按容量大优先，弹性按容量小优先以把大机留给大任务。
func OutranksNative(a, b *NativeRunner, req Requirements) bool {
	if a.Ephemeral != b.Ephemeral {
		return !a.Ephemeral
	}
	ca, cb := a.effectiveCapacity(req), b.effectiveCapacity(req)
	if !a.Ephemeral {
		return cb.Less(ca)
	}
	if a.Spot != b.Spot {
		return !a.Spot
	}
	return ca.Less(cb)
}

// Snapshot 是一次领取时全部 active Native Runner（只来自 ci_runners）的快照。
type Snapshot struct {
	Natives map[int64]*NativeRunner
}

func (s *Snapshot) natives() []*NativeRunner {
	out := make([]*NativeRunner, 0, len(s.Natives))
	for _, id := range slices.Sorted(maps.Keys(s.Natives)) {
		out = append(out, s.Natives[id])
	}
	return out
}

func (s *Snapshot) hasCompatible(req Requirements) bool {
	for _, r := range s.natives() {
		if r.Mismatch(req) == "" {
			return true
		}
	}
	return false
}

// WaitReason 返回没有 Runner 能放下 req 时的等待原因：需要多少，各兼容 Runner 的容量和当前状态。
func (s *Snapshot) WaitReason(req Requirements) string {
	need := req.Resources
	var lines []string
	everFits := false
	for _, f := range s.natives() {
		if f.Mismatch(req) != "" {
			continue
		}
		status := "空闲"
		if f.Running > 0 {
			status = "执行中"
		}
		switch {
		case f.Cap != nil:
			capa := f.Cap.ExecutorCapacity(string(req.Executor))
			matchCap, usingNominal := f.Cap.MatchCapacity(string(req.Executor), f.Ephemeral, req.StrictResources)
			if matchCap.Covers(need) {
				everFits = true
			}
			switch {
			case usingNominal:
				lines = append(lines, fmt.Sprintf("%s 标称套餐 %s（实际可用 %s，%s）", f.Name, matchCap, capa, status))
			case f.Ephemeral && f.Cap.NominalValid():
				lines = append(lines, fmt.Sprintf("%s 实际可用 %s（标称套餐 %s，严格模式未按标称匹配，%s）", f.Name, capa, *f.Cap.Nominal, status))
			default:
				lines = append(lines, fmt.Sprintf("%s 容量 %s（%s）", f.Name, capa, status))
			}
		case f.LegacyFree != nil:
			everFits = true
			lines = append(lines, fmt.Sprintf("%s 空闲 %s（旧版 Runner，没有上报容量）", f.Name, nonNegative(*f.LegacyFree)))
		}
	}
	if len(lines) > maxReasonResources {
		lines = append(lines[:maxReasonResources], fmt.Sprintf("等 %d 台", len(lines)))
	}
	detail := strings.Join(lines, "；")
	if detail == "" {
		detail = "没有兼容的 Runner"
	}
	if !everFits {
		return fmt.Sprintf("没有 Runner 的容量满足 job 声明的 resources（需要 %s）：%s。调小 resources 或增加更大的机器", need, detail)
	}
	return fmt.Sprintf("等待资源释放（需要 %s）：%s", need, detail)
}

func nonNegative(r store.Resources) store.Resources {
	return store.Resources{CPU: max(r.CPU, 0), Memory: max(r.Memory, 0)}
}

// QuotaCounts 是一个候选 job 的共用配额现状（在持有仓库配额锁的事务中读取）。
type QuotaCounts struct {
	RepoID int64
	// RepoRunning 是仓库中 running 的 job 数，RepoMax 是仓库的 max_concurrency（0 为不限）。
	RepoRunning, RepoMax int
	// Siblings 是同一个矩阵中 running 的变体数（job 没有 max-parallel 时为 0）。
	Siblings int
}

// Quotas 读取候选 job 的共用配额现状（Reserver 用数据库实现，核心的单元测试用内存实现）。
type Quotas interface {
	Counts(j *cistore.Job) (QuotaCounts, error)
}

// Selector 在一次领取中逐个考察候选 job（按队列顺序），为 self 至多选出 1 个任务。
type Selector struct {
	snap   *Snapshot
	self   *NativeRunner
	quotas Quotas
	busy   bool
	// Chosen 是选中的 job（至多 1 个）。
	Chosen []*cistore.Job
	// Skip 是没有选中的 job → 原因。
	Skip map[int64]string
}

// NewSelector 返回为 self 选 job 的选择器（单机单任务上限 1）。reportedRunning 是 Runner 自己上报的正在执行的 job 数。
func NewSelector(snap *Snapshot, self *NativeRunner, reportedRunning int, quotas Quotas) *Selector {
	return &Selector{
		snap:   snap,
		self:   self,
		quotas: quotas,
		busy:   reportedRunning > 0 || self.Running > 0,
		Skip:   map[int64]string{},
	}
}

// Blocked 判断 self 现在不能接任何 job（Server 账本或 Runner 上报已有在途任务）。
func (p *Selector) Blocked() bool { return p.self.Running > 0 || p.busy }

// Full 判断已经选满单机上限（1 个任务）。
func (p *Selector) Full() bool { return len(p.Chosen) >= 1 || p.self.Running > 0 }

// Consider 考察一个候选 job：可以选时加入 Chosen 并返回 true 表示停止继续考察，否则在 Skip 中记录原因。
func (p *Selector) Consider(j *cistore.Job) (bool, error) {
	if p.Blocked() || p.Full() {
		return true, nil
	}
	req := RequirementsOf(j)
	if why := p.self.Mismatch(req); why != "" {
		if !p.snap.hasCompatible(req) {
			p.Skip[j.ID] = why
		}
		return false, nil
	}
	if !p.self.Fits(req) {
		p.Skip[j.ID] = p.snap.WaitReason(req)
		return false, nil
	}
	q, err := p.quotas.Counts(j)
	if err != nil {
		return false, err
	}
	if q.RepoMax > 0 && q.RepoRunning >= q.RepoMax {
		p.Skip[j.ID] = fmt.Sprintf("仓库并发上限 %d", q.RepoMax)
		return false, nil
	}
	if j.Spec.MaxParallel > 0 && q.Siblings >= j.Spec.MaxParallel {
		p.Skip[j.ID] = fmt.Sprintf("矩阵 max-parallel = %d", j.Spec.MaxParallel)
		return false, nil
	}
	p.Chosen = append(p.Chosen, j)
	p.self.Add(req)
	return true, nil
}
