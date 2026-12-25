// Package cloudreview 实现可选的 Dot / Codex Cloud MCP 审计端点、
// 事件订阅投递、防抖与快速 CI 门禁、三段式长租约及只读演练存储。
//
// 本包仅读写 ai_mcp_* 与 ai_cloud_* 表（只读查询存量 dev_work_items 做独立性核查），
// 绝不写入 ai_requests / ai_reviews、不发布 Check Run 或 PR Review、不影响合并门禁。
package cloudreview

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

const (
	ProtocolVersion = "1.0"
	BriefTemplateV  = "codex-review-brief/v1"
	HandbookURI     = "kiln://mcp/review-handbook/v1"
	ScopeReview     = "mcp:review"

	EventReviewReady     = "review.ready"
	EventReviewCancelled = "review.cancelled"

	ModePRDiff         = "pr_diff"
	ModeManualSnapshot = "manual_snapshot"
	ModeDesign         = "design"
	ModeRereview       = "rereview"

	TaskDebouncing = "debouncing"
	TaskWaitingCI  = "waiting_ci"
	TaskReady      = "ready"
	TaskRunning    = "running"
	TaskBlocked    = "blocked"
	TaskSucceeded  = "succeeded"
	TaskFailed     = "failed"
	TaskTimedOut   = "timed_out"
	TaskCancelled  = "cancelled"

	PhaseStarting  = "starting"
	PhaseRunning   = "running"
	PhaseSucceeded = "succeeded"
	PhaseFailed    = "failed"
	PhaseTimedOut  = "timed_out"
	PhaseCancelled = "cancelled"

	ActionStartNew       = "start_new"
	ActionResumeSession  = "resume_session"
	ActionReconcile      = "reconcile"
	ActionIdle           = "idle"
	ActionStop           = "stop"
	ActionArchiveSession = "archive_session"

	ArchiveNone      = "none"
	ArchiveConfirmed = "confirmed"
	ArchiveArchived  = "archived"
	ArchiveFailed    = "failed"

	SubModeCompact  = "compact_json"
	SubModeReceipt  = "upload_receipt"
	SubModeFailure  = "failure"
	PreStartFailed  = "pre_start_failed"
	CompactMaxBytes = 16 << 10
	MaxCmdNoteLines = 20

	DefaultSubscriptionTTL = 7 * 24 * time.Hour
	DefaultVerifyCacheTTL  = 6 * time.Hour
	DefaultRenewalLead     = 24 * time.Hour
	DefaultRenotifyAfter   = 2 * time.Minute
	DefaultSweepInterval   = 5 * time.Second
	DefaultDeliveryBatch   = 20
	DefaultMaxDeliverTries = 8
	DefaultUploadTTL       = 75 * time.Minute
	DefaultUploadMaxPuts   = 1
	DefaultUploadMaxBytes  = 512 << 10
	DefaultOAuthCodeTTL    = 5 * time.Minute
	DefaultOAuthTokenTTL   = 24 * time.Hour
	DefaultRefreshTokenTTL = 30 * 24 * time.Hour

	defaultCloudAgent = "codex"
)

type AdminSession struct {
	Login     string
	CSRFToken string
	NonAdmin  bool
}

type BrowserAuth interface {
	AdminSession(r *http.Request) (*AdminSession, error)
	LoginURL(next string) string
}

type CICheck struct {
	Name   string `json:"name"`
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
}

type CISnapshot struct {
	HeadSHA    string    `json:"head_sha"`
	CapturedAt time.Time `json:"captured_at"`
	Checks     []CICheck `json:"checks"`
	Required   []string  `json:"required,omitempty"`
	Incomplete bool      `json:"incomplete"`
}

type CIProvider interface {
	Snapshot(ctx context.Context, repoID int64, pr int, headSHA, baseRef string) (*CISnapshot, error)
}

type Config struct {
	PublicURL          string
	MasterKey          []byte
	AdminToken         string
	EnableDirectUpload bool
	SweepInterval      time.Duration
	SubscriptionTTL    time.Duration
	VerifyCacheTTL     time.Duration
	RenewalLead        time.Duration
	RenotifyInterval   time.Duration
	UploadTTL          time.Duration
	UploadMaxBytes     int
	UploadMaxPuts      int
	SupportedModels    []ModelCapability
}

type Deps struct {
	DB            *store.DB
	CI            CIProvider
	BrowserAuth   BrowserAuth
	Log           *slog.Logger
	WebhookClient *http.Client
	Now           func() time.Time
}

type Service struct {
	cfg           Config
	db            *store.DB
	ci            CIProvider
	browserAuth   BrowserAuth
	log           *slog.Logger
	webhookClient *http.Client
	now           func() time.Time
	models        []ModelCapability
}

func New(cfg Config, d Deps) *Service {
	if cfg.SweepInterval <= 0 {
		cfg.SweepInterval = DefaultSweepInterval
	}
	if cfg.SubscriptionTTL <= 0 {
		cfg.SubscriptionTTL = DefaultSubscriptionTTL
	}
	if cfg.VerifyCacheTTL <= 0 {
		cfg.VerifyCacheTTL = DefaultVerifyCacheTTL
	}
	if cfg.RenewalLead <= 0 {
		cfg.RenewalLead = DefaultRenewalLead
	}
	if cfg.RenotifyInterval <= 0 {
		cfg.RenotifyInterval = DefaultRenotifyAfter
	}
	if cfg.UploadMaxBytes <= 0 {
		cfg.UploadMaxBytes = DefaultUploadMaxBytes
	}
	if cfg.UploadMaxPuts <= 0 {
		cfg.UploadMaxPuts = DefaultUploadMaxPuts
	}
	models := cfg.SupportedModels
	if len(models) == 0 {
		models = defaultSupportedModels()
	}
	now := d.Now
	if now == nil {
		now = time.Now
	}
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	return &Service{
		cfg:           cfg,
		db:            d.DB,
		ci:            d.CI,
		browserAuth:   d.BrowserAuth,
		log:           log,
		webhookClient: d.WebhookClient,
		now:           now,
		models:        models,
	}
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func sha256Bytes(data []byte) []byte {
	sum := sha256.Sum256(data)
	return sum[:]
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("cloudreview marshal: %v", err))
	}
	return b
}
