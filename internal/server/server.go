package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1/runnerv1connect"
	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/cloud/gcp"
	"github.com/hewenyu/kilnflow.dev/internal/db"
	"github.com/hewenyu/kilnflow.dev/internal/endpoint"
	"github.com/hewenyu/kilnflow.dev/internal/forge"
	gh "github.com/hewenyu/kilnflow.dev/internal/github"
	"github.com/hewenyu/kilnflow.dev/internal/gitref"
	"github.com/hewenyu/kilnflow.dev/internal/secretbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/admin"
	"github.com/hewenyu/kilnflow.dev/internal/server/auth"
	"github.com/hewenyu/kilnflow.dev/internal/server/autotag"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/autoscale"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cicheck"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/engine"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/planner"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/publish"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/retention"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/runnerapi"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/gitcred"
	"github.com/hewenyu/kilnflow.dev/internal/server/gitread"
	"github.com/hewenyu/kilnflow.dev/internal/server/ingest"
	"github.com/hewenyu/kilnflow.dev/internal/server/logstore"
	"github.com/hewenyu/kilnflow.dev/internal/server/mergequeue"
	"github.com/hewenyu/kilnflow.dev/internal/server/mqevents"
	"github.com/hewenyu/kilnflow.dev/internal/server/notify"
	"github.com/hewenyu/kilnflow.dev/internal/server/oidc"
	"github.com/hewenyu/kilnflow.dev/internal/server/outbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/server/web"

	"github.com/hewenyu/kilnflow.dev/internal/buildinfo"
)

const (
	// getAppTimeout 是启动时读取 App 信息的超时。
	getAppTimeout = 30 * time.Second
	// appRetryInterval 是启动时没能读到 App 信息之后的懒加载重试间隔：事件处理的热路径不能每个事件都请求 GitHub。
	appRetryInterval = time.Minute
	// githubHTTPTimeout 是单个 GitHub API 请求的超时（包括上传 Release asset）。
	githubHTTPTimeout = 5 * time.Minute
	// readHeaderTimeout 是读取 HTTP 请求头的超时。
	readHeaderTimeout = 30 * time.Second
	// maxHeaderBytes 是 HTTP 请求头的字节上限。
	maxHeaderBytes = 64 << 10
	// idleTimeout 是 keep-alive 连接空闲多久后关闭（不影响进行中的长轮询和上传）。
	idleTimeout = 2 * time.Minute
	// shutdownTimeout 是退出时等待进行中的 HTTP 请求结束的时间。
	shutdownTimeout = 10 * time.Second
	// shutdownGrace 是退出时让进行中的请求自然结束的时间，之后取消仍未结束的请求的 ctx：
	// Runner 的长轮询（Acquire）最长要等 AcquireLongPoll（默认 25 秒），不取消就等不到它们结束。
	// 小于 shutdownTimeout，给被取消的请求留出返回的时间。
	shutdownGrace = 7 * time.Second
	// bgShutdownTimeout 是退出时等待后台循环结束的超时上限。
	bgShutdownTimeout = 15 * time.Second
	// serverSingletonLockKey 是启动时抢占的数据库会话级单实例锁键名。
	serverSingletonLockKey   = "kiln:server-singleton"
	singletonHeartbeatPeriod = 30 * time.Second
	// Connect RPC 请求体分级上限与非 CAS 请求体读超时。
	maxAdminRPCMessage      = 2 << 20
	maxRunnerRPCMessage     = 5 << 20
	maxPublicAuthRPCMessage = 64 << 10
	rpcReadTimeout          = 30 * time.Second
	publicAuthRateBurst     = 30
	publicAuthRatePerSec    = 5
	publicAuthMaxIPKeys     = 4096
	// maxCASObject 是通过预签名 URL 上传的单个对象的上限。
	maxCASObject = cas.MaxObjectSize
	// repoOutboxConcurrency 是按仓库执行的合并队列与自动打 tag outbox 车道的最大并发数。
	repoOutboxConcurrency = 4
)

// appInfo 是 GitHub App 自身的信息，启动时读取一次。
type appInfo struct {
	Slug string
	// BotLogin 是 App 的 bot 账号（<slug>[bot]），用于识别本 App 触发的事件。
	BotLogin string
}

// Server 是 kiln-server。
type Server struct {
	cfg *Config
	db  *store.DB
	gh  *gh.Client
	app atomic.Pointer[appInfo]
	// appTried 是上次尝试读取 App 信息的时间（UnixNano）：启动时失败之后按 appRetryInterval 懒加载重试。
	appTried atomic.Int64
	cas      *cas.FSStore
	logs     *logstore.Store
	log      *slog.Logger

	keys *auth.Keys
	oidc *oidc.Issuer
	// hub 唤醒长轮询中的 Acquire 和各后台循环。
	hub *notify.Hub

	engine *engine.Engine
	// outbox 在业务事务中写入 Check Run 同步记录，outboxWorker 负责投递。
	outbox       *outbox.Writer
	outboxWorker *outbox.Worker
	planner      *planner.Planner
	// ingest 接收 webhook、处理事件，执行显式的刷新仓库和补对账，以及可选的周期对账。
	ingest *ingest.Ingester
	// runnerAPI 实现 RunnerService（注册、认证、调度、结果提交）。
	runnerAPI *runnerapi.Service
	// publish 领取并执行发布 job。
	publish *publish.Worker
	// mergeQueue 是合并队列（PLAN #28）。
	mergeQueue *mergequeue.Service
	// autoTag 给经过 PR 合入默认分支的 commit 打 tag 并规划发布（PLAN #29.4）。
	autoTag *autotag.Service
	// gitCred 是按操作签发 git 凭据的登记；没有配置 GitHub App 时为 nil。
	gitCred            *gitcred.Registry
	cloud              *cloud.Registry
	autoscale          *autoscale.Controller
	admin              *admin.Service
	dashboard          *web.Dashboard
	retention          *retention.Collector
	readTimeout        time.Duration
	singletonHeartbeat time.Duration
	bgShutdownWait     time.Duration
	publicAuthLimiter  *ipRateLimiter

	appMu     sync.Mutex
	appClosed bool
	appWG     sync.WaitGroup
	appCtx    context.Context
	appCancel context.CancelFunc
}

// New 连接数据库、执行迁移并初始化 Server。
func New(ctx context.Context, cfg *Config, log *slog.Logger) (*Server, error) {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, err
	}
	logs, err := logstore.New(filepath.Join(cfg.DataDir, logDir))
	if err != nil {
		pool.Close()
		return nil, err
	}
	sdb := store.New(pool)
	sdb.Log = log
	appCtx, appCancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:       cfg,
		db:        sdb,
		cas:       &cas.FSStore{Root: filepath.Join(cfg.DataDir, "cas")},
		logs:      logs,
		log:       log,
		hub:       notify.NewHub(),
		appCtx:    appCtx,
		appCancel: appCancel,
	}
	if err := s.init(ctx); err != nil {
		s.stopAppLoad()
		pool.Close()
		return nil, err
	}
	return s, nil
}

// init 读取密钥、创建 GitHub 客户端，并组装 CI、合并两个领域和管理操作、Dashboard（K-ARCH-01：领域之间只通过这里注入的
// 接口和 outbox 事件交互）。
func (s *Server) init(ctx context.Context) error {
	var err error
	if s.keys, err = auth.Load(ctx, s.db, s.cfg.MasterKey, s.cfg.AdminToken); err != nil {
		return err
	}
	if s.cfg.GitHubAppID != 0 {
		key, err := gh.ParsePrivateKey(s.cfg.GitHubPrivateKey)
		if err != nil {
			return err
		}
		s.gh = &gh.Client{
			AppID: s.cfg.GitHubAppID, Key: key, APIURL: s.cfg.GitHubAPIURL, UploadURL: s.cfg.GitHubUploadURL,
			HTTP: &http.Client{Timeout: githubHTTPTimeout, CheckRedirect: gh.SafeRedirect},
		}
	}
	// 共用的机制
	s.oidc = oidc.New(s.db, oidc.Config{
		PublicURL: s.cfg.PublicURL,
		MasterKey: s.cfg.MasterKey,
	})
	s.outbox = outbox.NewWriter(s.gh != nil)
	s.outboxWorker = outbox.NewWorker(outbox.Deps{DB: s.db, Hub: s.hub, Log: s.log})
	git := gitread.New()
	if s.gh != nil {
		s.gitCred = gitcred.New(gitcred.Config{}, gitcred.Deps{GitHub: s.gh, Log: s.log})
	}
	var forgeFor mergequeue.ForgeFunc
	if s.gh != nil {
		forgeFor = func(r *store.Repo) forge.Repo { return forge.GitHub(s.gh, r.InstallationID, r.FullName()) }
	}

	// CI
	s.engine = engine.New(engine.Config{
		InfraRetryMax:  s.cfg.InfraRetryMax,
		LeaseTTL:       s.cfg.LeaseTTL,
		CancelGrace:    s.cfg.CancelGrace,
		SweepInterval:  s.cfg.SweepInterval,
		NonceRetention: runnerapi.NonceRetention,
	}, engine.Deps{
		DB: s.db, CAS: s.cas, Outbox: s.outbox, Hub: s.hub, Log: s.log,
		AttemptEnded: s.ciAttemptEnded, ReconcileGitCred: s.ciReconcileGitCred,
	})
	s.planner = planner.New(planner.Deps{DB: s.db, GitHub: s.gh, Git: git, Engine: s.engine, Outbox: s.outbox, Hub: s.hub, Log: s.log})
	cicheck.New(cicheck.Config{AppID: s.cfg.GitHubAppID, PublicURL: s.cfg.PublicURL},
		cicheck.Deps{DB: s.db, GitHub: s.gh, Logs: s.logs}).Register(s.outboxWorker)
	sched := scheduler.New(scheduler.Config{LeaseTTL: s.cfg.LeaseTTL},
		scheduler.Deps{DB: s.db, Engine: s.engine, Outbox: s.outbox, Log: s.log})
	s.runnerAPI = runnerapi.New(runnerapi.Config{
		LeaseTTL:        s.cfg.LeaseTTL,
		AcquireLongPoll: s.cfg.AcquireLongPoll,
		MasterKey:       s.cfg.MasterKey,
		CASChunkSize:    s.cfg.CASChunkSize,
	}, runnerapi.Deps{
		DB: s.db, GitHub: s.gh, GitCred: s.gitCred, CAS: s.cas, Keys: s.keys, Logs: s.logs,
		Engine: s.engine, Scheduler: sched, Hub: s.hub, Log: s.log,
	})
	publishDir := filepath.Join(s.cfg.DataDir, "publish")
	s.publish = publish.New(publish.Config{WorkDir: publishDir, MasterKey: s.cfg.MasterKey}, publish.Deps{
		DB: s.db, GitHub: s.gh, CAS: s.cas, Engine: s.engine, Outbox: s.outbox, Logs: s.logs, Hub: s.hub, Log: s.log,
	})
	s.cloud = cloud.NewRegistry(gcp.NewDriver(gcp.WithOIDCSigner(s.oidc)))
	autoscaleStore := autoscale.NewStore(s.db, s.cfg.MasterKey)
	s.autoscale = autoscale.NewController(autoscale.ControllerConfig{
		PublicURL: s.cfg.PublicURL,
	}, autoscale.ControllerDeps{
		DB: s.db, Store: autoscaleStore, Registry: s.cloud, Hub: s.hub, Log: s.log,
	})

	// 合并
	s.mergeQueue = mergequeue.New(mergequeue.Deps{
		DB: s.db, Forge: forgeFor, Outbox: s.outbox, Hub: s.hub, Log: s.log, PublicURL: s.cfg.PublicURL,
		Verifications: []store.VerificationSource{engine.PRVerifications},
	})
	s.outboxWorker.HandleConcurrent(mqevents.KindMergeQueue, repoOutboxConcurrency, s.mergeQueue.HandleOutbox)
	s.autoTag = autotag.New(autotag.Deps{
		DB: s.db, Forge: autotag.ForgeFunc(forgeFor), Planner: tagPlanner{s.planner}, Outbox: s.outbox, Hub: s.hub, Log: s.log,
	})
	s.outboxWorker.HandleConcurrent(mqevents.KindAutoTag, repoOutboxConcurrency, s.autoTag.HandleOutbox)
	s.outboxWorker.Handle(outbox.KindPRVerified, s.handlePRVerified)

	// 事件接入、保留策略、管理操作、Dashboard
	webhookTempDir := filepath.Join(s.cfg.DataDir, "tmp")
	if err := os.MkdirAll(webhookTempDir, 0o700); err != nil {
		return err
	}
	if err := ingest.CleanupWebhookTempFiles(webhookTempDir); err != nil {
		s.log.Warn("清理残留 webhook 临时文件失败", "dir", webhookTempDir, "err", err)
	}
	s.publicAuthLimiter = newIPRateLimiter(publicAuthRateBurst, publicAuthRatePerSec, publicAuthMaxIPKeys, time.Now)
	s.ingest = ingest.New(ingest.Config{
		WebhookSecret:     s.cfg.GitHubWebhookSecret,
		AllowedAccounts:   s.cfg.AllowedAccounts,
		ReconcileInterval: s.cfg.ReconcileInterval,
		ReconcileDelay:    s.cfg.ReconcileDelay,
		ReconcileRepos:    s.cfg.ReconcileRepos,
		WebhookTempDir:    webhookTempDir,
	}, ingest.Deps{
		DB: s.db, GitHub: s.gh, Planner: s.planner, Outbox: s.outbox, Engine: s.engine, Hub: s.hub, Log: s.log,
		IsSelf: s.isSelf, MergeQueue: s.mergeQueue, AutoTag: s.autoTag,
	})
	s.retention = retention.New(retention.Config{
		Retention: s.cfg.Retention, Interval: s.cfg.RetentionInterval, PublishWorkDir: publishDir,
	}, retention.Deps{
		DB: s.db, CAS: s.cas, Logs: s.logs, Log: s.log,
		Purgers: []retention.Purger{autoscalePurger{purger: autoscaleStore, hub: s.hub}, s.oidc, s.mergeQueue},
	})
	s.admin = admin.New(admin.Config{
		MasterKey:    s.cfg.MasterKey,
		PublicURL:    s.cfg.PublicURL,
		OAuthEnabled: s.cfg.GitHubClientID != "",
		Admins:       s.cfg.Admins,
		Users:        s.cfg.Users,
	}, admin.Deps{
		DB: s.db, Engine: s.engine, Planner: s.planner, Ingest: s.ingest, Logs: s.logs, CAS: s.cas,
		Keys: s.keys, AppSlug: s.appSlug,
		MergeQueue: s.mergeQueue, AutoTag: s.autoTag, Autoscale: autoscaleStore, Cloud: s.cloud, OIDC: s.oidc, Hub: s.hub, Log: s.log,
	})
	s.dashboard, err = web.New(web.Config{
		PublicURL:           s.cfg.PublicURL,
		GitHubClientID:      s.cfg.GitHubClientID,
		GitHubClientSecret:  s.cfg.GitHubClientSecret,
		GitHubAPIURL:        s.cfg.GitHubAPIURL,
		Admins:              s.cfg.Admins,
		Users:               s.cfg.Users,
		TrustedProxies:      s.cfg.TrustedProxies,
		LeaseTTL:            s.cfg.LeaseTTL,
		AcquireLongPoll:     s.cfg.AcquireLongPoll,
		MasterKeyConfigured: len(s.cfg.MasterKey) == secretbox.KeySize,
	}, web.Deps{
		DB:      s.db,
		Admin:   s.admin,
		Keys:    s.keys,
		Log:     s.log,
		AppSlug: s.appSlug,
	})
	return err
}

// ciAttemptEnded 在 CI attempt 结束的事务提交之后使它在签发登记中失效：吊销它的全部源码 token，之后不再签发
// （engine.Deps.AttemptEnded）。
func (s *Server) ciAttemptEnded(ctx context.Context, attemptID int64) {
	if s.gitCred != nil {
		s.gitCred.Invalidate(ctx, attemptID)
	}
}

// ciReconcileGitCred 对账 CI 在签发登记中的 attempt（engine.Deps.ReconcileGitCred）：running 是 engine 对 attempts 表的
// 只读查询，已经结束的失效。
func (s *Server) ciReconcileGitCred(ctx context.Context, running func(ctx context.Context, ids []int64) ([]int64, error)) error {
	if s.gitCred == nil {
		return nil
	}
	_, err := s.gitCred.Reconcile(ctx, running)
	return err
}

// waitGitCred 在关闭时有界地等待签发登记在后台的吊销（attempt 失效时发起），最多等一次失效的总时限；等不到的 token
// 到期自然失效。
func (s *Server) waitGitCred() {
	if s.gitCred == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), gitcred.DefaultInvalidateTimeout)
	defer cancel()
	if err := s.gitCred.Wait(ctx); err != nil {
		s.log.Warn("关闭时没有等到 git 凭据的后台吊销结束，未吊销的到期自然失效", "err", err)
	}
}

// logDir 是数据目录中的日志目录（CI attempt 的日志）。
const logDir = "logs"

// handlePRVerified 处理 PR 的一个验证结束的事件：通过时提名自动入队并通知合并队列。
func (s *Server) handlePRVerified(ctx context.Context, payload []byte) error {
	var p outbox.PRVerifiedPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return fmt.Errorf("outbox 记录的 payload 无法解析：%w", err)
	}
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		if p.Passed {
			if err := mqevents.NominateAutoMerge(ctx, s.outbox, tx, p.RepoID, p.PR); err != nil {
				return err
			}
		}
		return mqevents.KickMergeQueue(ctx, s.outbox, tx, p.RepoID, p.PR)
	})
	if err == nil {
		s.hub.KickOutbox()
	}
	return err
}

type autoscalePurger struct {
	purger retention.Purger
	hub    *notify.Hub
}

func (p autoscalePurger) Purge(ctx context.Context, cutoff time.Time) (map[string]int64, error) {
	res, err := p.purger.Purge(ctx, cutoff)
	if res["cloud_cache_disks_expired"] > 0 && p.hub != nil {
		p.hub.All()
	}
	return res, err
}

// tagPlanner 用 CI 的规划器实现 autotag.Planner：自动打出的 tag 按 push 事件规划，保留真实的发布发起者和它是否是机器人。
type tagPlanner struct{ p *planner.Planner }

func (t tagPlanner) PlanTagPush(ctx context.Context, ev autotag.TagPush) ([]int64, error) {
	return t.p.PlanEvent(ctx, &planner.Request{
		Repo: ev.Repo, Event: gitref.EventPush, Ref: gitref.TagPrefix + ev.Tag, SHA: ev.SHA,
		SenderLogin: ev.Sender, SenderIsBot: ev.SenderIsBot, Source: store.SourceAutoTag,
	})
}

func (s *Server) stopAppLoad() {
	s.appMu.Lock()
	defer s.appMu.Unlock()
	if s.appClosed {
		return
	}
	s.appClosed = true
	if s.appCancel != nil {
		s.appCancel()
	}
}

// Close 停止接纳新的后台 App 信息读取、取消在途请求，等它们结束后关闭数据库。
func (s *Server) Close() {
	s.stopAppLoad()
	s.appWG.Wait()
	s.db.Close()
}

// checkSelf 判断 login 是否为本 App 的 bot 账号；App 身份尚未加载时 ready 为 false。
func (s *Server) checkSelf(login string) (self, ready bool) {
	app := s.appNow()
	if app == nil {
		return false, false
	}
	return strings.EqualFold(login, app.BotLogin), true
}

func (s *Server) isSelf(login string) bool {
	self, _ := s.checkSelf(login)
	return self
}

// appSlug 只读缓存，不触发懒加载。
func (s *Server) appSlug() string {
	if app := s.app.Load(); app != nil {
		return app.Slug
	}
	return ""
}

// appNow 返回 App 信息：启动时没有读到（失败）时安排一次后台重试，这次返回 nil。重试不阻塞事件处理、不在热路径上
// 请求 GitHub；成功之后不再请求，失败后至少隔 appRetryInterval 再试。
func (s *Server) appNow() *appInfo {
	if app := s.app.Load(); app != nil {
		return app
	}
	if s.gh == nil {
		return nil // 没有配置 GitHub App：读不到，也不重试
	}
	now := time.Now().UnixNano()
	last := s.appTried.Load()
	if last != 0 && now-last < int64(appRetryInterval) {
		return nil
	}
	if !s.appTried.CompareAndSwap(last, now) {
		return nil // 别的 goroutine 正在重试
	}
	ctx := context.Background()
	s.appMu.Lock()
	if s.appClosed {
		s.appMu.Unlock()
		return nil
	}
	if s.appCtx != nil {
		ctx = s.appCtx
	}
	s.appWG.Add(1)
	s.appMu.Unlock()
	go func() {
		defer s.appWG.Done()
		s.loadApp(ctx)
	}()
	return nil
}

// loadApp 读取 App 信息。失败时只记录错误：此时无法识别本 App 触发的事件，其他功能不受影响。
func (s *Server) loadApp(ctx context.Context) {
	// 记录尝试时间：启动时的读取和懒加载重试都从这里开始计时，失败后至少隔 appRetryInterval 再试。
	s.appTried.Store(time.Now().UnixNano())
	ctx, cancel := context.WithTimeout(ctx, getAppTimeout)
	defer cancel()
	app, err := s.gh.GetApp(ctx)
	if err != nil {
		s.log.Error("读取 App 信息失败（检查 KILN_GITHUB_APP_ID 和私钥）", "err", err)
		return
	}
	s.app.Store(&appInfo{Slug: app.Slug, BotLogin: app.Slug + "[bot]"})
	s.log.Info("GitHub App", "slug", app.Slug, "id", app.ID)
}

// Handler 返回 Server 的全部 HTTP 路由。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /webhook", s.ingest.HandleWebhook)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := s.db.Ping(r.Context()); err != nil {
			// healthz 不需要认证：错误详情（可能含数据库地址和用户名）只写日志
			s.log.Warn("healthz：数据库不可用", "err", err)
			http.Error(w, "db: unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ok\n")
	})
	route, h := runnerv1connect.NewRunnerServiceHandler(s.runnerAPI,
		connect.WithReadMaxBytes(maxRunnerRPCMessage),
		connect.WithRequestGate(s.runnerRequestGate),
		connect.WithInterceptors(runnerapi.ErrorInterceptor(s.log)))
	mux.Handle(route, limitPublicAuthBody(h))
	route, h = admin.NewHandler(s.admin, s.keys, connect.WithReadMaxBytes(maxAdminRPCMessage))
	mux.Handle(route, h)
	mux.HandleFunc("/cas/{digest}", s.handleCAS)
	s.oidc.Register(mux)
	s.dashboard.Register(mux)
	return mux
}

// OIDC 返回 Server 的自托管 OIDC Issuer 实例。
func (s *Server) OIDC() *oidc.Issuer { return s.oidc }

// Run 启动后台循环和 HTTP 服务，直到 ctx 结束；返回前先停止接纳并取消进行中的同步规划，再等待后台循环退出。
func (s *Server) Run(ctx context.Context) (retErr error) {
	singletonLock, err := s.acquireSingletonLock(ctx)
	if err != nil {
		return err
	}
	skipUnlock := false
	defer func() {
		if skipUnlock {
			if cerr := singletonLock.Discard(ctx); cerr != nil {
				s.log.Warn("关闭单实例启动锁连接失败", "err", cerr)
			}
			return
		}
		if uerr := singletonLock.Release(ctx); uerr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("释放单实例启动锁失败：%w", uerr))
		}
	}()

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	hbCtx, stopHB := context.WithCancel(runCtx)
	var hbWG sync.WaitGroup
	lockLost := make(chan error, 1)
	hbWG.Go(func() {
		t := time.NewTicker(durationOr(s.singletonHeartbeat, singletonHeartbeatPeriod))
		defer t.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-t.C:
			}
			if err := singletonLock.Check(hbCtx); err != nil {
				if hbCtx.Err() != nil {
					return
				}
				s.log.Error("单实例启动锁心跳检测失败，触发控制面退出", "lock", serverSingletonLockKey, "pid", singletonLock.PID(), "err", err)
				lockLost <- fmt.Errorf("单实例启动锁丢失（%s）：%w", serverSingletonLockKey, err)
				cancelRun()
				return
			}
		}
	})
	defer func() {
		stopHB()
		hbWG.Wait()
		select {
		case lostErr := <-lockLost:
			skipUnlock = true
			retErr = errors.Join(retErr, lostErr)
		default:
		}
	}()

	if err := s.engine.ExtendLeasesOnStartup(runCtx); err != nil {
		return err
	}
	if err := s.publish.ResetClaims(runCtx); err != nil {
		return err
	}
	if s.gh != nil {
		s.loadApp(runCtx)
	} else {
		s.log.Warn("没有配置 GitHub App（KILN_GITHUB_APP_ID），只能使用 Runner 和管理接口")
	}
	bgCtx, stop := context.WithCancel(runCtx)
	var wg sync.WaitGroup
	var runningMu sync.Mutex
	running := map[string]struct{}{}
	startLoop := func(name string, fn func(context.Context)) {
		runningMu.Lock()
		running[name] = struct{}{}
		runningMu.Unlock()
		wg.Go(func() {
			defer func() {
				runningMu.Lock()
				delete(running, name)
				runningMu.Unlock()
			}()
			s.runLoop(bgCtx, name, fn)
		})
	}
	defer func() {
		stop()
		waitTimeout := durationOr(s.bgShutdownWait, bgShutdownTimeout)
		if !waitGroupWithTimeout(&wg, waitTimeout) {
			skipUnlock = true
			runningMu.Lock()
			pending := make([]string, 0, len(running))
			for name := range running {
				pending = append(pending, name)
			}
			runningMu.Unlock()
			slices.Sort(pending)
			s.log.Warn("等待后台循环退出超时，跳过主动释放单实例锁", "timeout", waitTimeout, "loops", pending)
		}
		s.waitGitCred()
	}()
	defer s.stopAppLoad()
	startLoop("ingest", s.ingest.Run)
	startLoop("outbox", s.outboxWorker.Run)
	startLoop("engine-sweeper", s.engine.RunSweeper)
	startLoop("publish", s.publish.Run)
	if s.gh != nil && s.cfg.ReconcileInterval > 0 && len(s.cfg.ReconcileRepos) > 0 {
		startLoop("reconcile", s.ingest.RunReconcile)
	}
	startLoop("retention", s.retention.Run)
	startLoop("autoscale", s.autoscale.Run)
	startLoop("mergequeue", s.mergeQueue.Run)
	startLoop("autotag", s.autoTag.Run)

	srv := s.newHTTPServer(logRequests(s.log, s.Handler()))
	return serveHTTP(runCtx, srv, shutdownGrace, shutdownTimeout, func() {
		s.log.Info("kiln-server 已启动", "listen", s.cfg.Listen, "public_url", s.cfg.PublicURL, "version", buildinfo.Version())
		s.warnInsecurePublicURL()
	}, s.stopAppLoad)
}

func durationOr(v, def time.Duration) time.Duration {
	if v > 0 {
		return v
	}
	return def
}

func (s *Server) acquireSingletonLock(ctx context.Context) (*store.AdvisoryLock, error) {
	lock, locked, err := store.AcquireAdvisoryLock(ctx, s.db, serverSingletonLockKey)
	if err != nil {
		return nil, fmt.Errorf("获取单实例启动锁失败：%w", err)
	}
	if !locked {
		return nil, fmt.Errorf("已有另一个 kiln-server 实例持有单实例启动锁（%s），请先停止旧实例后再启动", serverSingletonLockKey)
	}
	return lock, nil
}

func isPublicRunnerAuthProcedure(path string) bool {
	return path == runnerv1connect.RunnerServiceEnrollProcedure || path == runnerv1connect.RunnerServiceAuthenticateProcedure
}

func (s *Server) runnerRequestGate(ctx context.Context, spec connect.Spec, peer connect.Peer, header http.Header) (context.Context, error) {
	if isPublicRunnerAuthProcedure(spec.Procedure) {
		if rawLen := header.Get("Content-Length"); rawLen != "" {
			if n, err := strconv.ParseInt(rawLen, 10, 64); err == nil && n > maxPublicAuthRPCMessage {
				return nil, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("请求体超过上限（最大 %d 字节）", maxPublicAuthRPCMessage))
			}
		}
		if s.publicAuthLimiter != nil && !s.publicAuthLimiter.allow(s.clientIP(peer.Addr, header)) {
			return nil, connect.NewError(connect.CodeResourceExhausted, errors.New("请求过于频繁，请稍后重试"))
		}
		return ctx, nil
	}
	tok, ok := strings.CutPrefix(header.Get("Authorization"), "Bearer ")
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("未认证：缺少 access token"))
	}
	if _, err := s.keys.VerifyToken(tok, runnerapi.AccessTokenAudience); err != nil {
		return nil, connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("未认证：%w", err))
	}
	return ctx, nil
}

type ipTokenBucket struct {
	tokens float64
	last   time.Time
}

type ipRateLimiter struct {
	mu             sync.Mutex
	capacity, rate float64
	maxKeys        int
	now            func() time.Time
	buckets        map[string]ipTokenBucket
}

func newIPRateLimiter(capacity, rate float64, maxKeys int, now func() time.Time) *ipRateLimiter {
	if now == nil {
		now = time.Now
	}
	return &ipRateLimiter{capacity: capacity, rate: rate, maxKeys: maxKeys, now: now, buckets: make(map[string]ipTokenBucket)}
}

func (l *ipRateLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= l.maxKeys {
			l.evictLocked(now)
		}
		b = ipTokenBucket{tokens: l.capacity, last: now}
	} else if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens = min(l.capacity, b.tokens+elapsed*l.rate)
		b.last = now
	}
	if b.tokens < 1 {
		l.buckets[key] = b
		return false
	}
	b.tokens--
	l.buckets[key] = b
	return true
}

func (l *ipRateLimiter) evictLocked(now time.Time) {
	var oldestKey string
	var oldestLast time.Time
	for k, b := range l.buckets {
		if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 && b.tokens+elapsed*l.rate >= l.capacity {
			delete(l.buckets, k)
			continue
		}
		if oldestKey == "" || b.last.Before(oldestLast) {
			oldestKey, oldestLast = k, b.last
		}
	}
	if len(l.buckets) >= l.maxKeys && oldestKey != "" {
		delete(l.buckets, oldestKey)
	}
}

func (s *Server) isTrustedProxy(addr netip.Addr) bool {
	return s.cfg != nil && slices.ContainsFunc(s.cfg.TrustedProxies, func(p netip.Prefix) bool { return p.Contains(addr) })
}

func (s *Server) clientIP(remoteAddr string, header http.Header) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil || host == "" {
		host = remoteAddr
	}
	remote, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	remote = remote.Unmap()
	if !s.isTrustedProxy(remote) {
		return remote.String()
	}
	var hops []string
	for _, v := range header.Values("X-Forwarded-For") {
		for part := range strings.SplitSeq(v, ",") {
			hops = append(hops, strings.TrimSpace(part))
		}
	}
	for _, raw := range slices.Backward(hops) {
		addr, err := netip.ParseAddr(raw)
		if err != nil {
			return remote.String()
		}
		addr = addr.Unmap()
		if !s.isTrustedProxy(addr) {
			return addr.String()
		}
	}
	return remote.String()
}

func limitPublicAuthBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isPublicRunnerAuthProcedure(r.URL.Path) {
			r.Body = http.MaxBytesReader(w, r.Body, maxPublicAuthRPCMessage)
		}
		next.ServeHTTP(w, r)
	})
}

type readDeadlineBody struct {
	io.ReadCloser
	rc        *http.ResponseController
	remaining int64
	hasLen    bool
	cleared   atomic.Bool
}

func (b *readDeadlineBody) clear() {
	if b.cleared.CompareAndSwap(false, true) {
		_ = b.rc.SetReadDeadline(time.Time{})
	}
}

func (b *readDeadlineBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if b.hasLen && n > 0 {
		b.remaining -= int64(n)
	}
	if errors.Is(err, io.EOF) || (b.hasLen && b.remaining <= 0) {
		b.clear()
	}
	return n, err
}

func withReadDeadline(timeout time.Duration, next http.Handler) http.Handler {
	if timeout <= 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method == http.MethodPost || r.Method == http.MethodPut) &&
			!strings.HasPrefix(r.URL.Path, "/cas/") &&
			r.ContentLength != 0 {
			rc := http.NewResponseController(w)
			if rc.SetReadDeadline(time.Now().Add(timeout)) == nil {
				r.Body = &readDeadlineBody{
					ReadCloser: r.Body,
					rc:         rc,
					remaining:  r.ContentLength,
					hasLen:     r.ContentLength > 0,
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) newHTTPServer(h http.Handler) *http.Server {
	return &http.Server{
		Addr:              s.cfg.Listen,
		Handler:           withReadDeadline(durationOr(s.readTimeout, rpcReadTimeout), h),
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
	}
}

func (s *Server) warnInsecurePublicURL() {
	u, err := url.Parse(s.cfg.PublicURL)
	if err == nil && u.Scheme == "http" && !endpoint.IsLoopbackHost(u.Hostname()) {
		s.log.Warn("KILN_PUBLIC_URL 使用明文 HTTP：Dashboard 会话 Cookie 未启用 Secure，OAuth/OIDC 生产环境要求 HTTPS", "public_url", s.cfg.PublicURL)
	}
}

func waitGroupWithTimeout(wg *sync.WaitGroup, timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-done:
		return true
	case <-t.C:
		return false
	}
}

func (s *Server) runLoop(ctx context.Context, name string, fn func(context.Context)) {
	const restartBackoff = time.Second
	for {
		panicked := false
		func() {
			defer func() {
				if r := recover(); r != nil {
					panicked = true
					s.log.Error("后台循环异常恢复", "loop", name, "panic", r, "stack", string(debug.Stack()))
				}
			}()
			fn(ctx)
		}()
		if ctx.Err() != nil {
			return
		}
		if !panicked {
			s.log.Error("后台循环意外提前退出，将重启", "loop", name)
		}
		t := time.NewTimer(restartBackoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

func serveHTTP(ctx context.Context, srv *http.Server, grace, timeout time.Duration, started, stopping func()) error {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", srv.Addr)
	if err != nil {
		stopping()
		return err
	}
	reqCtx, cancelRequests := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelRequests()
	srv.BaseContext = func(net.Listener) context.Context { return reqCtx }
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	started()
	select {
	case <-ctx.Done():
		stopping()
		t := time.AfterFunc(grace, cancelRequests)
		defer t.Stop()
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		defer cancel()
		if err := srv.Shutdown(sctx); err != nil {
			_ = srv.Close()
			return err
		}
		return nil
	case err := <-errCh:
		stopping()
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

// Unwrap 让 http.ResponseController 能找到底层的 ResponseWriter（设置读写超时、全双工等）。
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// runnerServicePath 是 RunnerService 的路由前缀（Connect 的路径为 /<服务全名>/<方法>）。
const runnerServicePath = "/" + runnerv1connect.RunnerServiceName + "/"

// logRequests 以 debug 级别记录 HTTP 请求；不记录 Dashboard 前端的静态文件、healthz 和 Runner 成功的高频调用。
func logRequests(log *slog.Logger, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		h.ServeHTTP(sw, r)
		runner := strings.HasPrefix(r.URL.Path, runnerServicePath)
		if runner && sw.status < http.StatusBadRequest {
			return // Runner 的高频调用不记录
		}
		if strings.HasPrefix(r.URL.Path, "/assets/") || r.URL.Path == "/favicon.svg" || r.URL.Path == "/healthz" {
			return
		}
		log.Debug("http", "method", r.Method, "path", r.URL.Path, "status", sw.status, "dur", time.Since(start).Round(time.Millisecond))
	})
}
