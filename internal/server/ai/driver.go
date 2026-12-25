package ai

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	gh "github.com/hewenyu/kilnflow.dev/internal/github"
	"github.com/hewenyu/kilnflow.dev/internal/server/gitread"
	"github.com/hewenyu/kilnflow.dev/internal/server/notify"
	"github.com/hewenyu/kilnflow.dev/internal/server/outbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

const (
	SourceAIReview = "ai-review"
	CheckName      = "ai-review"
	DisplayName    = "AI 审计"

	StateDebouncing = "debouncing"
	StateWaitingCI  = "waiting_ci"
	StateReady      = "ready"
	StateRunning    = "running"
	StateSucceeded  = "succeeded"
	StateFailed     = "failed"
	StateCancelled  = "cancelled"
	StateSkipped    = "skipped"

	PhaseStarting  = "starting"
	PhaseRunning   = "running"
	PhaseSucceeded = "succeeded"
	PhaseFailed    = "failed"
	PhaseTimedOut  = "timed_out"
	PhaseCancelled = "cancelled"

	KindCheckRun = "ai.check_run"
	KindPRReview = "ai.pr_review"

	DefaultSweepInterval = 5 * time.Second
)

var (
	ErrNotFound    = errors.New("找不到 AI 审计记录")
	ErrStaleEpoch  = errors.New("AI 审计 attempt 的 epoch 已过期")
	ErrInvalidArg  = errors.New("参数无效")
	ErrInvalidStat = errors.New("当前状态不允许此操作")
)

type RunSignal struct {
	RunID    int64
	RepoID   int64
	RepoName string
	PRNumber int
	HeadRef  string
	HeadSHA  string
	BaseRef  string
	BaseSHA  string
	Provider string
	Model    string
	Epoch    int64
	Reason   string
}

type Driver interface {
	Name() string
	NotifyReady(ctx context.Context, sig RunSignal) error
	NotifyCancelled(ctx context.Context, sig RunSignal) error
}

type Config struct {
	PublicURL string
	AppID     int64
}

type Deps struct {
	DB              *store.DB
	GitHub          *gh.Client
	Git             *gitread.Reader
	Outbox          *outbox.Writer
	Hub             *notify.Hub
	Log             *slog.Logger
	CIVerifications store.VerificationSource
	Now             func() time.Time
}

type Service struct {
	cfg     Config
	db      *store.DB
	gh      *gh.Client
	git     *gitread.Reader
	outbox  *outbox.Writer
	hub     *notify.Hub
	log     *slog.Logger
	ciVerif store.VerificationSource
	nowFn   func() time.Time

	mu      sync.RWMutex
	drivers map[string]Driver
}

func New(cfg Config, d Deps) *Service {
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	nowFn := d.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Service{
		cfg:     cfg,
		db:      d.DB,
		gh:      d.GitHub,
		git:     d.Git,
		outbox:  d.Outbox,
		hub:     d.Hub,
		log:     log,
		ciVerif: d.CIVerifications,
		nowFn:   nowFn,
		drivers: map[string]Driver{},
	}
}

func (s *Service) RegisterDriver(d Driver) {
	if d == nil || d.Name() == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drivers[d.Name()] = d
}

func (s *Service) driver(name string) Driver {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.drivers[name]
}

func (s *Service) now() time.Time {
	return s.nowFn().UTC()
}

func (s *Service) notifyReady(ctx context.Context, sig RunSignal) {
	d := s.driver(sig.Provider)
	if d == nil {
		return
	}
	if err := d.NotifyReady(ctx, sig); err != nil {
		s.log.Warn("通知云端审计驱动就绪失败", "provider", sig.Provider, "run", sig.RunID, "err", err)
	}
}

func (s *Service) notifyCancelled(ctx context.Context, sig RunSignal) {
	d := s.driver(sig.Provider)
	if d == nil {
		return
	}
	if err := d.NotifyCancelled(ctx, sig); err != nil {
		s.log.Warn("通知云端审计驱动取消失败", "provider", sig.Provider, "run", sig.RunID, "err", err)
	}
}

type Run struct {
	ID                 int64
	RepoID             int64
	RepoName           string
	Provider           string
	Model              string
	TriggerSource      string
	Sender             string
	PRNumber           int
	HeadRepoID         int64
	HeadRef            string
	HeadSHA            string
	BaseRef            string
	BaseSHA            string
	FamilyID           int64
	GroupKey           string
	RerunOf            *int64
	TriggerMode        string
	FastChecks         []string
	DebounceSeconds    int
	DebounceUntil      *time.Time
	MaxConcurrency     int
	BindTimeoutSeconds int
	TimeoutSeconds     int
	LostRetries        int
	RulesCommit        string
	RulesDigest        string
	Instructions       string
	AllowedRepos       []string
	ConfigError        string
	Warnings           string
	State              string
	StateReason        string
	Epoch              int64
	AttemptCount       int
	LostCount          int
	CurrentAttemptID   *int64
	CheckRunID         *int64
	Verdict            string
	ReportJSON         []byte
	SummaryMarkdown    string
	ReviewURL          string
	CreatedAt          time.Time
	ReadyAt            *time.Time
	StartedAt          *time.Time
	FinishedAt         *time.Time
	PurgedAt           *time.Time
	UpdatedAt          time.Time
}

type Attempt struct {
	ID                int64
	RunID             int64
	Number            int
	Epoch             int64
	IdempotencyKey    string
	EnvironmentID     string
	SessionID         string
	SessionURL        string
	TaskBrief         string
	Phase             string
	BindDeadline      time.Time
	BoundAt           *time.Time
	ExecutionDeadline time.Time
	OutcomeReason     string
	Verdict           string
	ReportJSON        []byte
	RawOutput         string
	StartedAt         time.Time
	FinishedAt        *time.Time
}

func (r *Run) signal(reason string) RunSignal {
	return RunSignal{
		RunID:    r.ID,
		RepoID:   r.RepoID,
		RepoName: r.RepoName,
		PRNumber: r.PRNumber,
		HeadRef:  r.HeadRef,
		HeadSHA:  r.HeadSHA,
		BaseRef:  r.BaseRef,
		BaseSHA:  r.BaseSHA,
		Provider: r.Provider,
		Model:    r.Model,
		Epoch:    r.Epoch,
		Reason:   reason,
	}
}

func isOpenState(state string) bool {
	switch state {
	case StateDebouncing, StateWaitingCI, StateReady, StateRunning:
		return true
	default:
		return false
	}
}

func isTerminalState(state string) bool {
	switch state {
	case StateSucceeded, StateFailed, StateCancelled, StateSkipped:
		return true
	default:
		return false
	}
}
