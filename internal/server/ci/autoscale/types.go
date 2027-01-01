// Package autoscale 实现多云弹性按需临时 Runner 的纯函数扩容规划与状态持久化。
package autoscale

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// ScaleMode 是模板的弹性扩容模式。
type ScaleMode string

const (
	ScaleModeOff         ScaleMode = "off"
	ScaleModeMissingOnly ScaleMode = "missing_only"
	ScaleModeAuto        ScaleMode = "auto"
)

// InstanceState 是云实例生命周期状态。
type InstanceState string

const (
	InstanceCreating   InstanceState = "creating"
	InstanceBooting    InstanceState = "booting"
	InstanceOnline     InstanceState = "online"
	InstanceDraining   InstanceState = "draining"
	InstanceDeleting   InstanceState = "deleting"
	InstanceTerminated InstanceState = "terminated"
	InstanceFailed     InstanceState = "failed"
)

// Active 返回实例是否仍占用云端实例配额。
func (s InstanceState) Active() bool {
	switch s {
	case InstanceCreating, InstanceBooting, InstanceOnline, InstanceDraining, InstanceDeleting:
		return true
	}
	return false
}

// Terminal 返回实例是否已结束生命周期。
func (s InstanceState) Terminal() bool {
	return s == InstanceTerminated || s == InstanceFailed
}

// CacheDiskState 是云端持久化缓存数据盘的生命周期状态。
type CacheDiskState string

const (
	CacheDiskCreating CacheDiskState = "creating"
	CacheDiskAttached CacheDiskState = "attached"
	CacheDiskIdle     CacheDiskState = "idle"
	CacheDiskDeleting CacheDiskState = "deleting"
	CacheDiskDeleted  CacheDiskState = "deleted"
	CacheDiskFailed   CacheDiskState = "failed"
)

// Active 返回缓存盘是否尚未进入终态。
func (s CacheDiskState) Active() bool {
	switch s {
	case CacheDiskCreating, CacheDiskAttached, CacheDiskIdle, CacheDiskDeleting:
		return true
	}
	return false
}

// Terminal 返回缓存盘是否已进入终态。
func (s CacheDiskState) Terminal() bool {
	return s == CacheDiskDeleted || s == CacheDiskFailed
}

// ToxicCacheDiskBootFailureThreshold 是触发毒盘熔断淘汰的连续未上线启动失败次数阈值。
const ToxicCacheDiskBootFailureThreshold = 2

// 缓存数据盘生命周期删除/淘汰原因常量。
const (
	DiskDeletionPoolCap        = "pool_cap"
	DiskDeletionAccountBudget  = "account_idle_budget"
	DiskDeletionGlobalBudget   = "global_idle_budget"
	DiskDeletionIdleExpired    = "idle_expired"
	DiskDeletionConfigMismatch = "config_mismatch"
	DiskDeletionManual         = "manual_delete"
	DiskDeletionToxic          = "toxic_boot_failures"
	DiskDeletionCreateFailed   = "create_failed"
)

// 扩容触发原因常量。
const (
	TriggerMissing  = "missing"
	TriggerOverflow = "overflow"
)

var (
	// ErrNotFound 表示请求的云账号、模板或实例不存在。
	ErrNotFound = errors.New("弹性伸缩记录不存在")
	// ErrInvalidTransition 表示云实例当前状态不允许执行目标迁移。
	ErrInvalidTransition = errors.New("云实例状态不允许该转换")
	// ErrActiveInstances 表示云账号或模板仍有活跃实例，禁止执行破坏归属的变更。
	ErrActiveInstances = errors.New("存在活跃弹性实例")
	// ErrActiveCacheDisks 表示云账号或模板仍有非终态缓存数据盘，禁止执行破坏归属的变更或删除。
	ErrActiveCacheDisks = errors.New("存在未释放缓存数据盘")
	// ErrConfigChanged 表示云账号或模板配置已变更或停用，当前建机意图已失效。
	ErrConfigChanged = errors.New("弹性伸缩配置已变更")
)

// ActiveInstancesError 携带阻塞操作的活跃实例数量。
type ActiveInstancesError struct {
	Count int
}

func (e *ActiveInstancesError) Error() string {
	return fmt.Sprintf("仍有 %d 台活跃弹性实例", e.Count)
}

func (e *ActiveInstancesError) Unwrap() error { return ErrActiveInstances }

// ActiveCacheDisksError 携带阻塞操作的非终态缓存数据盘数量。
type ActiveCacheDisksError struct {
	Count int
}

func (e *ActiveCacheDisksError) Error() string {
	return fmt.Sprintf("仍有 %d 块未释放缓存数据盘", e.Count)
}

func (e *ActiveCacheDisksError) Unwrap() error { return ErrActiveCacheDisks }

// CloudProvider 表示持久化的云账号配置（不含明文凭据）。
type CloudProvider struct {
	ID                int64
	Name              string
	Kind              string
	Enabled           bool
	MaxInstances      int
	MaxIdleCacheDisks *int
	Config            json.RawMessage
	HasCredentials    bool
	CredentialsHint   string
	ConfigRevision    int64
	LastError         string
	LastCheckedAt     *time.Time
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// ProviderInput 是创建或更新云账号的输入。
type ProviderInput struct {
	Name              string
	Kind              string
	Enabled           bool
	MaxInstances      int
	MaxIdleCacheDisks *int
	Config            json.RawMessage
	Credentials       []byte
	CredentialsHint   string
	ClearCredentials  bool
}

// CloudTemplate 表示持久化的弹性 Runner 规格模板。
type CloudTemplate struct {
	ID                        int64
	ProviderID                int64
	Name                      string
	Pool                      string
	ScaleMode                 ScaleMode
	Platforms                 []string
	Executors                 []string
	CPU                       float64
	MemoryBytes               int64
	Spot                      bool
	HourlyCostUSD             float64
	OSLicensePerVCPUHourlyUSD float64
	DiskGBMonthlyUSD          float64
	EphemeralIPHourlyUSD      float64
	MinBillingSeconds         int
	Priority                  int
	MaxInstances              int
	QueueGraceSeconds         int
	IdleTimeoutSeconds        int
	FirstIdleTimeoutSeconds   int
	FastIdleTimeoutSeconds    int
	MaxLifetimeSeconds        int
	CacheDiskEnabled          bool
	CacheDiskSizeGB           int
	ConfigRevision            int64
	ProviderConfig            json.RawMessage
	CooldownUntil             *time.Time
	LastError                 string
	CreatedAt                 time.Time
	UpdatedAt                 time.Time
}

// TemplateInput 是创建或更新弹性模板的输入。
type TemplateInput struct {
	ProviderID                int64
	Name                      string
	Pool                      string
	ScaleMode                 ScaleMode
	Platforms                 []string
	Executors                 []string
	CPU                       float64
	MemoryBytes               int64
	Spot                      bool
	HourlyCostUSD             float64
	OSLicensePerVCPUHourlyUSD float64
	DiskGBMonthlyUSD          float64
	EphemeralIPHourlyUSD      float64
	MinBillingSeconds         int
	Priority                  int
	MaxInstances              int
	QueueGraceSeconds         int
	IdleTimeoutSeconds        int
	FirstIdleTimeoutSeconds   int
	FastIdleTimeoutSeconds    int
	MaxLifetimeSeconds        int
	CacheDiskEnabled          bool
	CacheDiskSizeGB           int
	ProviderConfig            json.RawMessage
}

// CloudInstance 表示持久化的云端弹性实例记录。
type CloudInstance struct {
	ID                        int64
	ProviderID                int64
	TemplateID                int64
	Name                      string
	Zone                      string
	ProviderRef               string
	RequestID                 string
	RunnerID                  *int64
	CacheDiskID               *int64
	CacheDiskName             string
	State                     InstanceState
	Spot                      bool
	CPU                       float64
	BootDiskSizeGB            int
	HourlyCostUSD             float64
	OSLicensePerVCPUHourlyUSD float64
	DiskGBMonthlyUSD          float64
	EphemeralIPHourlyUSD      float64
	MinBillingSeconds         int
	TriggerReason             string
	TerminationReason         string
	JobsExecuted              int
	BilledReported            bool
	CreatedAt                 time.Time
	BootedAt                  *time.Time
	TerminatedAt              *time.Time
	ZoneFallbackNote          string
	LastError                 string
}

// CloudCacheDisk 表示持久化的云端缓存数据盘记录。
type CloudCacheDisk struct {
	ID                 int64
	ProviderID         int64
	TemplateID         int64
	Name               string
	Zone               string
	ProviderRef        string
	SizeGB             int
	DiskType           string
	ArchKey            string
	LastRepoID         *int64
	DiskGBMonthlyUSD   float64
	State              CacheDiskState
	AttachedInstanceID *int64
	BootFailures       int
	CooldownUntil      *time.Time
	LastUsedAt         time.Time
	CreatedAt          time.Time
	DeletedAt          *time.Time
	BilledReported     bool
	DeletionReason     string
	LastError          string
}

// CreateCacheDiskInput 是为扩容实例创建新缓存数据盘意图的输入。
type CreateCacheDiskInput struct {
	ProviderID       int64
	TemplateID       int64
	InstanceID       int64
	Name             string
	Zone             string
	SizeGB           int
	DiskType         string
	ArchKey          string
	LastRepoID       *int64
	DiskGBMonthlyUSD float64
}

// ZoneHealth 表示单个云账号与模板在指定可用区的健康度统计。
type ZoneHealth struct {
	ProviderID     int64
	TemplateID     int64
	Zone           string
	StockoutCount  int
	PreemptCount   int
	SuccessCount   int
	LastStockoutAt *time.Time
	LastPreemptAt  *time.Time
	LastSuccessAt  *time.Time
	UpdatedAt      time.Time
}

// CreateInstanceIntentInput 是创建云实例意图与绑定注册令牌的输入。
type CreateInstanceIntentInput struct {
	ProviderID                int64
	TemplateID                int64
	ExpectedProviderRevision  int64
	ExpectedTemplateRevision  int64
	Name                      string
	Pool                      string
	RequestID                 string
	Spot                      bool
	CPU                       float64
	BootDiskSizeGB            int
	HourlyCostUSD             float64
	OSLicensePerVCPUHourlyUSD float64
	DiskGBMonthlyUSD          float64
	EphemeralIPHourlyUSD      float64
	MinBillingSeconds         int
	TriggerReason             string
	EnrollTokenTTL            time.Duration
}

// MonthlyUsage 表示按月聚合的弹性算力用量与拆项估算费用。
type MonthlyUsage struct {
	Month            string
	ProviderKind     string
	ProviderName     string
	TemplateName     string
	Spot             bool
	Launches         int
	Failures         int
	Preemptions      int
	JobsExecuted     int
	RuntimeSeconds   int64
	ExecSeconds      int64
	ComputeCostUSD   float64
	LicenseCostUSD   float64
	DiskCostUSD      float64
	IPCostUSD        float64
	EstimatedCostUSD float64
	UpdatedAt        time.Time
}

// UsageReportInput 是终态实例结算月度用量的输入。
type UsageReportInput struct {
	InstanceID       int64
	Month            string
	ProviderKind     string
	ProviderName     string
	TemplateName     string
	Failed           bool
	Preempted        bool
	JobsExecuted     int
	RuntimeSeconds   int64
	ExecSeconds      int64
	ComputeCostUSD   float64
	LicenseCostUSD   float64
	DiskCostUSD      float64
	IPCostUSD        float64
	EstimatedCostUSD float64
}

// CacheDiskUsageReportInput 是终态缓存数据盘结算月度存储费用的输入。
type CacheDiskUsageReportInput struct {
	DiskID       int64
	Month        string
	ProviderKind string
	ProviderName string
	TemplateName string
	Spot         bool
}
