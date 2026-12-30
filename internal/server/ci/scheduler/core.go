// Package scheduler 是 CI 的调度核心（PLAN #32、PLAN #14）：Native Runner（含常驻与弹性临时 Runner）经唯一原子领取入口
// 从 pending 队列中按硬约束和固定择优规则选 job。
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
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

const (
	// SchedDelay 是为了让更合适的 Runner 领取而跳过一个 job 的最长时间（PLAN #14.3 的延迟调度）。
	SchedDelay = 10 * time.Second
	// maxReasonResources 是等待原因中最多列出的 Runner 数。
	maxReasonResources = 5
)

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
	// Exclusive 表示需要独占 Native Runner（引用了 secret 或声明了 signing 的 host job，PLAN #8.5）。
	Exclusive bool
	// StrictResources 表示要求按实测可用容量逐字节严格匹配，不走独占弹性机标称套餐语义。
	StrictResources bool
}

// RequirementsOf 计算 job 的 Requirements。
func RequirementsOf(j *cistore.Job) Requirements {
	r := Requirements{
		Platform: j.Platform, Executor: j.Executor, Pool: j.Spec.Pool,
		Resources:       store.Resources{CPU: j.Spec.CPU, Memory: j.Spec.MemoryBytes},
		Exclusive:       j.Executor == workflow.ExecutorHost && (len(j.Spec.Secrets) > 0 || j.Spec.Signing != nil),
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

// accepts 描述一台 Runner 能接哪些 job（pool、平台、executor、能力）。核心的 mismatch 和候选 SQL 的预过滤（filterArgs）都只由它得出。
type accepts struct {
	label     string
	pool      string
	platforms []string
	executors []string
	native    string
	caps      map[string]bool
	lacks     func(capability string) string
}

// mismatch 检查 pool、executor/平台和能力，返回不能执行的原因（空表示可以）。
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

// NativeRunner 是调度时的一台 Native Runner（来自 runners JOIN ci_runners）：能力、容量和账本（PLAN #14.1、#14.2）。
//
// 账本来自 Server 自己的记录：正在这台 Runner 上执行的 job 声明的 resources 之和（按 executor 分开），加上本次已经选中的。
// job 只有在声明的资源不超过有效容量减去账本时才能领取——不论 Runner 是否空闲。有效容量 = 机器规格 - 预留，再与这种 executor
// 的固定上限（cgroup、docker 虚拟机）取较小值；所有 executor 合计也不超过机器规格 - 预留。没有上报容量的旧版 Runner 按它
// 上报的空闲资源判断。
type NativeRunner struct {
	ID        int64
	Name      string
	Pool      string
	Drain     bool
	Online    bool // 最近 store.RunnerOnlineWindow 内领取过
	Ephemeral bool
	Spot      bool
	Platforms []string
	Executors []string
	// Cap 为 nil 表示旧版 Runner 没有上报容量，这时用 LegacyFree（没有上报时为 nil，不按资源判断）。
	Cap        *store.RunnerCapacity
	LegacyFree *store.Resources
	// Used 是正在执行（包括本次已选中）的 job 声明的资源，按 executor 分开。
	Used map[string]store.Resources
	// Running 是正在执行（包括本次已选中）的 job 数；Exclusive 是其中需要独占 Runner 的数量。
	Running   int
	Exclusive int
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

func (f *NativeRunner) usedTotal() store.Resources {
	var t store.Resources
	for _, u := range f.Used {
		t = t.Add(u)
	}
	return t
}

func (f *NativeRunner) capacityFor(executor string) (store.Resources, bool) {
	if f.Cap != nil {
		return f.Cap.ExecutorCapacity(executor), true
	}
	return store.Resources{}, false
}

// Free 返回这种 executor 的 job 现在还能用的资源；known 为 false 表示不知道。
func (f *NativeRunner) Free(executor string) (store.Resources, bool) {
	if f.Cap == nil {
		if f.LegacyFree == nil {
			return store.Resources{}, false
		}
		return f.LegacyFree.Sub(f.usedTotal()), true
	}
	total := f.Cap.Allocatable().Sub(f.usedTotal())
	perExec := f.Cap.ExecutorCapacity(executor).Sub(f.Used[executor])
	return store.Resources{CPU: min(total.CPU, perExec.CPU), Memory: min(total.Memory, perExec.Memory)}, true
}

// SlotFree 判断还能再执行一个 job（max_jobs；旧版 Runner 不知道上限，由它自己的 max_jobs 控制）。
func (f *NativeRunner) SlotFree() bool {
	return f.Cap == nil || f.Cap.MaxJobs <= 0 || f.Running < f.Cap.MaxJobs
}

// Fits 判断现在能否放下 req。
func (f *NativeRunner) Fits(req Requirements) bool {
	if f.Cap != nil {
		if matchCap, usingNominal := f.Cap.MatchCapacity(string(req.Executor), f.Ephemeral, req.StrictResources); usingNominal {
			if f.Running > 0 {
				return false
			}
			return matchCap.Covers(req.Resources)
		}
	}
	free, known := f.Free(string(req.Executor))
	return !known || free.Covers(req.Resources)
}

// AcceptsNow 判断 Native Runner 当前即可接受 req（在线、未暂停、能力与独占满足、槽位与容量足够；未上报容量的旧版按 Fits 放行）。
func (f *NativeRunner) AcceptsNow(req Requirements) bool {
	if !f.Online || f.Drain || f.Mismatch(req) != "" || !f.SlotFree() {
		return false
	}
	if f.Exclusive > 0 || (req.Exclusive && f.Running > 0) {
		return false
	}
	return f.Fits(req)
}

// Add 把 req 计入账本。
func (f *NativeRunner) Add(req Requirements) {
	if f.Used == nil {
		f.Used = map[string]store.Resources{}
	}
	f.Used[string(req.Executor)] = f.Used[string(req.Executor)].Add(req.Resources)
	f.Running++
	if req.Exclusive {
		f.Exclusive++
	}
}

func (f *NativeRunner) takesNow(req Requirements) bool {
	if !f.AcceptsNow(req) {
		return false
	}
	_, known := f.Free(string(req.Executor))
	return known
}

func (f *NativeRunner) spare(req Requirements) string {
	free, _ := f.Free(string(req.Executor))
	return "空闲 " + nonNegative(free).String()
}

// OutranksNative 判断 Native Runner a 按调度择优规则严格优于 b（满足严格弱序，PLAN #32.5）：
// 常驻优先于临时；常驻按空闲容量更多优先；临时按非 Spot 优先，同级按装箱优先（Running 更多、剩余容量更小优先）。
func OutranksNative(a, b *NativeRunner, req Requirements) bool {
	if a.Ephemeral != b.Ephemeral {
		return !a.Ephemeral
	}
	if !a.Ephemeral {
		fa, _ := a.Free(string(req.Executor))
		fb, _ := b.Free(string(req.Executor))
		return fb.Less(fa)
	}
	if a.Spot != b.Spot {
		return !a.Spot
	}
	if a.Running != b.Running {
		return a.Running > b.Running
	}
	if a.Running == 0 {
		return false
	}
	fa, _ := a.Free(string(req.Executor))
	fb, _ := b.Free(string(req.Executor))
	return fa.Less(fb)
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

// Better 返回另一台现在就能接 req、并且按择优规则严格优于 self 的 Runner 中最好的一台（没有时 ok 为 false）。
// 与 self 并列时不让：两台同样合适的 Runner 不会互相等待。
func (s *Snapshot) Better(self *NativeRunner, req Requirements) (best *NativeRunner, ok bool) {
	for _, r := range s.natives() {
		if r.ID == self.ID || !r.takesNow(req) || !OutranksNative(r, self, req) {
			continue
		}
		if !ok || OutranksNative(r, best, req) {
			best, ok = r, true
		}
	}
	return best, ok
}

func (s *Snapshot) hasCompatible(req Requirements) bool {
	for _, r := range s.natives() {
		if r.Mismatch(req) == "" {
			return true
		}
	}
	return false
}

// WaitReason 返回没有 Runner 能放下 req 时的等待原因：需要多少，各兼容 Runner 的容量和当前空闲。
func (s *Snapshot) WaitReason(req Requirements) string {
	need := req.Resources
	var lines []string
	everFits := false
	for _, f := range s.natives() {
		if f.Mismatch(req) != "" {
			continue
		}
		capa, known := f.capacityFor(string(req.Executor))
		free, _ := f.Free(string(req.Executor))
		switch {
		case known:
			matchCap, usingNominal := f.Cap.MatchCapacity(string(req.Executor), f.Ephemeral, req.StrictResources)
			if matchCap.Covers(need) {
				everFits = true
			}
			switch {
			case usingNominal:
				lines = append(lines, fmt.Sprintf("%s 标称套餐 %s（实际可用 %s）、空闲 %s", f.Name, matchCap, capa, nonNegative(free)))
			case f.Ephemeral && f.Cap.NominalValid():
				lines = append(lines, fmt.Sprintf("%s 实际可用 %s（标称套餐 %s，严格模式未按标称匹配）、空闲 %s", f.Name, capa, *f.Cap.Nominal, nonNegative(free)))
			default:
				lines = append(lines, fmt.Sprintf("%s 容量 %s、空闲 %s", f.Name, capa, nonNegative(free)))
			}
		case f.LegacyFree != nil:
			everFits = true
			lines = append(lines, fmt.Sprintf("%s 空闲 %s（旧版 Runner，没有上报容量）", f.Name, nonNegative(free)))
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

// QuotaCounts 是一个候选 job 的共用配额现状（在持有仓库配额锁的事务中读取，不含本次已选中的）。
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

// Selector 在一次领取中逐个考察候选 job（按队列顺序），决定哪些交给触发方的 Runner self（PLAN #32.5）。
type Selector struct {
	snap   *Snapshot
	self   *NativeRunner
	now    time.Time
	max    int
	quotas Quotas
	// busy 表示 self 在本次之前已有正在执行的 job（Runner 上报的或 Server 账本中的），独占的 job 要等它空闲。
	busy bool
	// Chosen 是选中的 job（按选中的顺序）。
	Chosen []*cistore.Job
	// Skip 是没有选中的 job → 原因。
	Skip map[int64]string
	// RetryAt 是为了让更合适的 Runner 领取而跳过的 job 中最早可以不再跳过的时间（零值表示没有）。
	RetryAt time.Time
	perRepo map[int64]int
}

// NewSelector 返回为 self 选 job 的选择器，最多选 maxJobs 个。reportedRunning 是 Runner 自己上报的正在执行的 job 数。
func NewSelector(snap *Snapshot, self *NativeRunner, now time.Time, maxJobs, reportedRunning int, quotas Quotas) *Selector {
	return &Selector{
		snap: snap, self: self, now: now, max: maxJobs, quotas: quotas,
		busy: reportedRunning > 0 || self.Running > 0,
		Skip: map[int64]string{}, perRepo: map[int64]int{},
	}
}

// Blocked 判断 self 现在不能接任何 job：正在执行独占的 job（host + secret/signing，PLAN #8.5），或者按 Server 账本没有空闲槽位。
func (p *Selector) Blocked() bool { return p.self.Exclusive > 0 || !p.self.SlotFree() }

// Full 判断已经选够（达到请求的数量或者槽位用完）。
func (p *Selector) Full() bool { return len(p.Chosen) >= p.max || !p.self.SlotFree() }

// Consider 考察一个候选 job：可以选时加入 Chosen，否则在 Skip 中记录原因。返回 true 表示不再继续考察（选中了独占的 job）。
// 硬约束的顺序：pool、平台与 executor、能力 → 独占 → 资源 → 仓库 max_concurrency → 矩阵 max-parallel；之后按择优规则让位。
func (p *Selector) Consider(j *cistore.Job) (bool, error) {
	req := RequirementsOf(j)
	if why := p.self.Mismatch(req); why != "" {
		if !p.snap.hasCompatible(req) {
			p.Skip[j.ID] = why
		}
		return false, nil
	}
	if req.Exclusive && (len(p.Chosen) > 0 || p.busy) {
		p.Skip[j.ID] = "引用了 secret 的 host job 需要独占 Runner，等待 Runner 空闲"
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
	if q.RepoMax > 0 && q.RepoRunning+p.perRepo[q.RepoID] >= q.RepoMax {
		p.Skip[j.ID] = fmt.Sprintf("仓库并发上限 %d", q.RepoMax)
		return false, nil
	}
	if j.Spec.MaxParallel > 0 {
		sib := q.Siblings
		for _, c := range p.Chosen {
			if c.JobName == j.JobName && c.RunID == j.RunID {
				sib++
			}
		}
		if sib >= j.Spec.MaxParallel {
			p.Skip[j.ID] = fmt.Sprintf("矩阵 max-parallel = %d", j.Spec.MaxParallel)
			return false, nil
		}
	}
	if j.QueuedAt != nil && p.now.Sub(*j.QueuedAt) < SchedDelay {
		if b, ok := p.snap.Better(p.self, req); ok {
			p.Skip[j.ID] = fmt.Sprintf("等待更合适的 %s 领取（%s）", b.Label(), b.spare(req))
			if at := j.QueuedAt.Add(SchedDelay); p.RetryAt.IsZero() || at.Before(p.RetryAt) {
				p.RetryAt = at
			}
			return false, nil
		}
	}
	p.Chosen = append(p.Chosen, j)
	p.perRepo[q.RepoID]++
	p.self.Add(req)
	return req.Exclusive, nil
}
