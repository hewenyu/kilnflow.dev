package runner

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1/runnerv1connect"
	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/rpcerr"
)

// fakeServer 是内存版的 RunnerService（实现 runnerv1connect.RunnerServiceHandler），
// 同时在 /cas/<digest>?sig=… 上提供预签名的 PUT / GET。不依赖 Server 的包，只按协议约定实现：
// 认证（ed25519 签名、Bearer token）、epoch 校验、日志按 offset 幂等追加、CAS 上传时校验 sha256。
type fakeServer struct {
	runnerv1connect.UnimplementedRunnerServiceHandler

	srv *httptest.Server

	mu sync.Mutex
	// 认证
	enrollToken string            // Enroll 接受的令牌
	pub         ed25519.PublicKey // Runner 的公钥（Enroll 时登记，或由 newTestRunner 设置）
	runnerID    int64
	tokenSeq    int
	token       string // 当前有效的 access token
	authCalls   int
	revoked     bool // Authenticate 和其他 RPC 都返回已吊销
	enrolls     []*runnerv1.EnrollRequest
	enrollKind  string // Enroll 返回的 Runner 类型（空表示旧版 Server，按 ci 处理）

	// Acquire
	jobs        []*runnerv1.JobSpec // 下一次 Acquire 返回的 job
	acquires    []*runnerv1.AcquireRequest
	acquireErrs []error // 依次作为 Acquire 的错误返回（之后恢复正常）
	acquireFail error   // 非 nil 时所有 Acquire 持续返回该错误
	drain       bool    // Acquire 的响应中带 drain 指令
	terminate   bool    // Acquire 的响应中带 terminate 指令
	// upgrade 不为 nil 时 Acquire 的响应中带这个升级指令，并且立即返回（不长轮询：让 Runner 在执行任务期间也不停地收到指令）
	upgrade           *runnerv1.UpgradeDirective
	acquireHook       func(*runnerv1.AcquireRequest)
	acquireEmptyAfter time.Duration // >0 时无任务长轮询在此时长后返回空响应
	wake              chan struct{} // 有新的 job 时唤醒长轮询

	retires []string // 收到的 Retire reason 列表

	// 每个 attempt 当前的 epoch；请求中的 epoch 不一致时返回 STALE_EPOCH
	epochs map[int64]int64

	// specs 是登记过的 job（IssueGitToken 据此校验仓库）。
	specs map[int64]*runnerv1.JobSpec

	secrets    map[string]string // FetchSecrets 返回的 secret
	secretsErr error
	// legacy 模拟只实现旧 RPC 的 Server：FetchSecrets、IssueGitToken、RevokeGitToken 返回 Unimplemented；
	// legacyGit 模拟探测之后回滚的 Server：只有 IssueGitToken、RevokeGitToken 返回 Unimplemented。
	legacy, legacyGit bool
	credCalls         int // FetchCredentials 的调用次数（新 Runner 不调用）
	// gitOps 是签发登记（与 Server 相同，键是 attempt、epoch、op），gitTokenSeq 用于生成 token。
	gitOps      map[fakeGitKey]*fakeGitOp
	gitTokenSeq int
	// issueErrs 依次作为 IssueGitToken 的错误返回（Server 明确返回的错误：不建操作，之后恢复正常）；issueLost 是之后多少次
	// 签发"已签出 token 但响应丢失"（登记 token 后直接断开连接，客户端得到它自己合成的 Unavailable，与真实的传输相同）；
	// issueBadGateway 是之后多少次 IssueGitToken 请求由"网关"回复普通的 HTTP 502（不到达 Server）。
	issueErrs       []error
	issueLost       int
	issueBadGateway int
	// issueGarbled 是之后多少次签发"已签出 token，但回复的正文无法解码"（代理改坏了 200 的正文）。
	issueGarbled int
	// issueProxy401 是之后多少次签发"已签出 token，但代理回复普通的 HTTP 401"。
	issueProxy401 int
	// issueHTTP 是到达 transport 的 IssueGitToken HTTP 请求数（含被"网关"拦下的）。
	issueHTTP int
	// issueHook 不为 nil 时在签发之前调用（不持有锁）：模拟 Server 慢。之后操作已被关闭的，与 Server 相同不签发、返回
	// FailedPrecondition。issueSentHook 在 token 已经交出、响应返回之前调用：模拟响应在途（之后关闭也拿得到这枚 token）。
	issueHook     func(*runnerv1.IssueGitTokenRequest)
	issueCtxHook  func(context.Context, *runnerv1.IssueGitTokenRequest) error
	issueSentHook func(*runnerv1.IssueGitTokenRequest)
	// revokeHook 不为 nil 时在处理每次 RevokeGitToken 之后调用（不持有锁）。
	revokeHook func(*runnerv1.RevokeGitTokenRequest)
	issues     []*runnerv1.IssueGitTokenRequest
	revokes    []*runnerv1.RevokeGitTokenRequest
	// gitEvents 是按到达顺序的 "issue <op>"、"revoke <op>"。
	gitEvents []string

	heartbeats    []*runnerv1.HeartbeatRequest
	heartbeatHook func(*runnerv1.HeartbeatRequest) (*runnerv1.HeartbeatResponse, error)

	logs        map[int64][]byte                 // attempt → 已提交的日志
	appendHook  func(*runnerv1.AppendLogRequest) // 不为 nil 时在处理每次 AppendLog 前调用（不持有锁）
	appendCalls int
	logLimit    int // >0 时日志总长超过它的追加被拒收（返回原 offset，与 Server 的上限一致）
	appendErrs  []error

	blobs           map[string][]byte
	casUploads      *cas.FSStore
	casChunkSize    int64
	casSupportsZstd bool
	casMaxBody      int64
	casSigGen       int
	casMethods      []string
	casPutEncodings []string
	putCalls        int
	patchCalls      int
	patchBytes      int64
	// putHook 不为 nil 时在每次 PUT 前调用，返回非 0 的状态码时直接以它响应（模拟上传失败）。
	putHook func(digest string) int
	// patchHook 不为 nil 时在每次 PATCH 时调用，返回 true 表示已由钩子接管响应。
	patchHook           func(w http.ResponseWriter, r *http.Request, digest, uploadID string, offset int64) bool
	prepareDownloadHook func(context.Context, *runnerv1.PrepareDownloadRequest) error

	completes    []*runnerv1.CompleteRequest
	completeErrs []error
	completeHook func(*runnerv1.CompleteRequest) // 不为 nil 时在处理每次 Complete 前调用（不持有锁）
	completed    chan *runnerv1.CompleteRequest
}

func newFakeServer(t *testing.T) *fakeServer {
	t.Helper()
	f := &fakeServer{
		enrollToken:  "enroll-token",
		runnerID:     7,
		wake:         make(chan struct{}, 1),
		epochs:       map[int64]int64{},
		specs:        map[int64]*runnerv1.JobSpec{},
		gitOps:       map[fakeGitKey]*fakeGitOp{},
		logs:         map[int64][]byte{},
		blobs:        map[string][]byte{},
		casUploads:   &cas.FSStore{Root: t.TempDir()},
		casChunkSize: cas.DefaultChunkSize,
		completed:    make(chan *runnerv1.CompleteRequest, 16),
	}
	mux := http.NewServeMux()
	mux.Handle(runnerv1connect.NewRunnerServiceHandler(f))
	mux.HandleFunc("/cas/{digest}", f.serveCAS)
	f.srv = httptest.NewServer(f.transport(mux))
	t.Cleanup(func() {
		f.srv.CloseClientConnections()
		f.srv.Close()
	})
	return f
}

func (f *fakeServer) URL() string { return f.srv.URL }

// faultKey 是请求 context 中的 *respFault：处理中设置，transport 据此改写回复（模拟 Server 与 Runner 之间的传输）。
type faultKey struct{}

// respFault 是 transport 对回复的改写。
type respFault int

const (
	// faultNone 原样写回。
	faultNone respFault = iota
	// faultDrop 丢掉回复、直接断开连接（Server 已经处理）。
	faultDrop
	// faultNotFound 回复普通的 HTTP 404（与真实的旧 Server 相同：生成的 handler 对不认识的 RPC 调用 http.NotFound）。
	faultNotFound
	// faultGarble 回复 200，但正文不是可以解码的 protobuf（例如代理改坏了正文；Server 已经处理）。
	faultGarble
	// faultProxy401 回复普通的 HTTP 401（反向代理的回复，不是 Kiln 的 Connect 错误；Server 已经处理）。
	faultProxy401
)

// setFault 设置这次请求的回复改写（请求不经过 transport 时什么也不做）。
func setFault(ctx context.Context, f respFault) {
	if p, ok := ctx.Value(faultKey{}).(*respFault); ok {
		*p = f
	}
}

// faultProcedures 是经过 transport 改写的 RPC。
var faultProcedures = map[string]bool{
	runnerv1connect.RunnerServiceIssueGitTokenProcedure:  true,
	runnerv1connect.RunnerServiceRevokeGitTokenProcedure: true,
	runnerv1connect.RunnerServiceFetchSecretsProcedure:   true,
}

// transport 在 Server 前面模拟传输：IssueGitToken 按 issueBadGateway 回复普通的 502（不到达 Server）；faultProcedures 的
// 回复先缓冲，处理结束后按处理中设置的 respFault 写回、断开连接、回复 404 或者改坏正文。
func (f *fakeServer) transport(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !faultProcedures[r.URL.Path] {
			next.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == runnerv1connect.RunnerServiceIssueGitTokenProcedure {
			f.mu.Lock()
			f.issueHTTP++
			bad := f.issueBadGateway > 0
			if bad {
				f.issueBadGateway--
			}
			f.mu.Unlock()
			if bad {
				http.Error(w, "Bad Gateway", http.StatusBadGateway)
				return
			}
		}
		fault := new(respFault)
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r.WithContext(context.WithValue(r.Context(), faultKey{}, fault)))
		switch *fault {
		case faultDrop:
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		case faultNotFound:
			http.NotFound(w, r)
			return
		case faultProxy401:
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		case faultGarble:
			maps.Copy(w.Header(), rec.Header())
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("\xff\xff\xff not a protobuf message"))
			return
		case faultNone:
		}
		maps.Copy(w.Header(), rec.Header())
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	})
}

// authorize 校验 Bearer token 和 epoch。
func (f *fakeServer) authorize(h http.Header, ref *runnerv1.AttemptRef) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.revoked {
		return rpcerr.RunnerRevoked()
	}
	if f.token == "" || h.Get("Authorization") != "Bearer "+f.token {
		return connect.NewError(connect.CodeUnauthenticated, errors.New("token 无效"))
	}
	if ref != nil {
		if e, ok := f.epochs[ref.AttemptId]; ok && e != ref.Epoch {
			return rpcerr.StaleEpoch()
		}
	}
	return nil
}

// expireToken 让当前 access token 失效（模拟 Server 重启或 token 过期）。
func (f *fakeServer) expireToken() {
	f.mu.Lock()
	f.token = "expired"
	f.mu.Unlock()
}

// addJob 让下一次 Acquire 返回 spec，并登记它的 epoch。
func (f *fakeServer) addJob(spec *runnerv1.JobSpec) {
	f.mu.Lock()
	f.jobs = append(f.jobs, spec)
	f.epochs[spec.Ref.AttemptId] = spec.Ref.Epoch
	f.specs[spec.Ref.AttemptId] = spec
	f.mu.Unlock()
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

// register 只登记 epoch 和 job（直接执行 job、不经过 Acquire 的测试使用）。
func (f *fakeServer) register(spec *runnerv1.JobSpec) {
	f.mu.Lock()
	f.epochs[spec.Ref.AttemptId] = spec.Ref.Epoch
	f.specs[spec.Ref.AttemptId] = spec
	f.mu.Unlock()
}

// putBlob 把内容放进 Server 的 CAS，返回 digest。
func (f *fakeServer) putBlob(b []byte) string {
	d := cas.Digest(b)
	f.mu.Lock()
	f.blobs[d] = b
	f.mu.Unlock()
	return d
}

func (f *fakeServer) blob(d string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.blobs[d]
	return b, ok
}

func (f *fakeServer) casRequestMethods() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.casMethods)
}

func (f *fakeServer) log(attempt int64) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return string(f.logs[attempt])
}

func (f *fakeServer) heartbeatCalls() []*runnerv1.HeartbeatRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*runnerv1.HeartbeatRequest(nil), f.heartbeats...)
}

func (f *fakeServer) completeCalls() []*runnerv1.CompleteRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*runnerv1.CompleteRequest(nil), f.completes...)
}

func (f *fakeServer) acquireRequests() []*runnerv1.AcquireRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*runnerv1.AcquireRequest(nil), f.acquires...)
}

func (f *fakeServer) retireReasons() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.retires)
}

func (f *fakeServer) setTerminate() {
	f.mu.Lock()
	f.terminate = true
	f.mu.Unlock()
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

// popErr 取出 errs 中的第一个错误。
func popErr(errs *[]error) error {
	if len(*errs) == 0 {
		return nil
	}
	err := (*errs)[0]
	*errs = (*errs)[1:]
	return err
}

func (f *fakeServer) Enroll(_ context.Context, req *connect.Request[runnerv1.EnrollRequest]) (*connect.Response[runnerv1.EnrollResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.enrolls = append(f.enrolls, req.Msg)
	if req.Msg.Token != f.enrollToken {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("注册令牌无效"))
	}
	f.pub = ed25519.PublicKey(req.Msg.PublicKey)
	return connect.NewResponse(&runnerv1.EnrollResponse{RunnerId: f.runnerID, Pool: "default", Kind: f.enrollKind}), nil
}

func (f *fakeServer) Authenticate(_ context.Context, req *connect.Request[runnerv1.AuthenticateRequest]) (*connect.Response[runnerv1.AuthenticateResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.authCalls++
	if f.revoked {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("已吊销"))
	}
	m := req.Msg
	msg := fmt.Sprintf("kiln-runner-auth:%d:%d:%s", m.RunnerId, m.Timestamp, m.Nonce)
	if m.RunnerId != f.runnerID || f.pub == nil || !ed25519.Verify(f.pub, []byte(msg), m.Signature) {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("签名无效"))
	}
	f.tokenSeq++
	f.token = fmt.Sprintf("tok-%d", f.tokenSeq)
	return connect.NewResponse(&runnerv1.AuthenticateResponse{AccessToken: f.token, ExpiresAt: time.Now().Add(time.Hour).Unix()}), nil
}

func (f *fakeServer) Acquire(ctx context.Context, req *connect.Request[runnerv1.AcquireRequest]) (*connect.Response[runnerv1.AcquireResponse], error) {
	if err := f.authorize(req.Header(), nil); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.acquires = append(f.acquires, req.Msg)
	hook := f.acquireHook
	err := popErr(&f.acquireErrs)
	if err == nil {
		err = f.acquireFail
	}
	f.mu.Unlock()
	if hook != nil {
		hook(req.Msg)
	}
	if err != nil {
		return nil, err
	}
	for {
		f.mu.Lock()
		// registry 指向不可达的本机地址：升级测试中 Runner 查询 latest 时不访问外网
		resp := &runnerv1.AcquireResponse{Directives: &runnerv1.RunnerDirectives{
			Drain: f.drain, Terminate: f.terminate, Upgrade: f.upgrade, UpgradeRegistry: "http://127.0.0.1:1/",
		}}
		if !f.drain && !f.terminate && req.Msg.MaxJobs > 0 && len(f.jobs) > 0 {
			n := min(int(req.Msg.MaxJobs), len(f.jobs))
			resp.Jobs, f.jobs = f.jobs[:n], f.jobs[n:]
		}
		drain := f.drain
		terminate := f.terminate
		f.mu.Unlock()
		// 与 Server 一致：不领取任务（max_jobs 为 0）时立即返回
		if len(resp.Jobs) > 0 || drain || terminate || req.Msg.MaxJobs <= 0 || resp.Directives.Upgrade != nil {
			return connect.NewResponse(resp), nil
		}
		f.mu.Lock()
		emptyAfter := f.acquireEmptyAfter
		f.mu.Unlock()
		var timerC <-chan time.Time
		if emptyAfter > 0 {
			timer := time.NewTimer(emptyAfter)
			timerC = timer.C
			defer timer.Stop()
		}
		// 长轮询：等新的 job 或请求结束
		select {
		case <-ctx.Done():
			return nil, connect.NewError(connect.CodeCanceled, ctx.Err())
		case <-timerC:
			return connect.NewResponse(resp), nil
		case <-f.wake:
		}
	}
}

func (f *fakeServer) Retire(_ context.Context, req *connect.Request[runnerv1.RetireRequest]) (*connect.Response[runnerv1.RetireResponse], error) {
	if err := f.authorize(req.Header(), nil); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.retires = append(f.retires, req.Msg.Reason)
	f.mu.Unlock()
	return connect.NewResponse(&runnerv1.RetireResponse{Accepted: true}), nil
}

// FetchCredentials 是旧 RPC：新 Runner 不调用，只记次数。
func (f *fakeServer) FetchCredentials(_ context.Context, req *connect.Request[runnerv1.FetchCredentialsRequest]) (*connect.Response[runnerv1.FetchCredentialsResponse], error) {
	if err := f.authorize(req.Header(), req.Msg.Ref); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.credCalls++
	return connect.NewResponse(&runnerv1.FetchCredentialsResponse{GitToken: "ghs_legacy_job_token", Secrets: f.secrets}), nil
}

// fakeNotFound 让这次请求像真实的旧 Server 一样得到普通的 404（transport 改写回复；客户端合成 Unimplemented，不是
// Server 发来的 Connect 错误）。返回的错误只用于结束处理，不会交给客户端。
func fakeNotFound(ctx context.Context) error {
	setFault(ctx, faultNotFound)
	return connect.NewError(connect.CodeUnimplemented, errors.New("transport 回复 404"))
}

func (f *fakeServer) FetchSecrets(ctx context.Context, req *connect.Request[runnerv1.FetchSecretsRequest]) (*connect.Response[runnerv1.FetchSecretsResponse], error) {
	if err := f.authorize(req.Header(), req.Msg.Ref); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case f.legacy:
		return nil, fakeNotFound(ctx)
	case f.secretsErr != nil:
		return nil, f.secretsErr
	}
	return connect.NewResponse(&runnerv1.FetchSecretsResponse{Secrets: f.secrets}), nil
}

func (f *fakeServer) Heartbeat(_ context.Context, req *connect.Request[runnerv1.HeartbeatRequest]) (*connect.Response[runnerv1.HeartbeatResponse], error) {
	if err := f.authorize(req.Header(), req.Msg.Ref); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.heartbeats = append(f.heartbeats, req.Msg)
	hook := f.heartbeatHook
	f.mu.Unlock()
	if hook != nil {
		resp, err := hook(req.Msg)
		if err != nil || resp != nil {
			return connect.NewResponse(resp), err
		}
	}
	return connect.NewResponse(&runnerv1.HeartbeatResponse{}), nil
}

func (f *fakeServer) AppendLog(_ context.Context, req *connect.Request[runnerv1.AppendLogRequest]) (*connect.Response[runnerv1.AppendLogResponse], error) {
	// 与 Server 一致：日志只要求 attempt 属于这个 Runner
	if err := f.authorize(req.Header(), req.Msg.Ref); err != nil {
		return nil, err
	}
	f.mu.Lock()
	hook := f.appendHook
	f.mu.Unlock()
	if hook != nil {
		hook(req.Msg)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.appendCalls++
	if err := popErr(&f.appendErrs); err != nil {
		return nil, err
	}
	id, off, data := req.Msg.Ref.AttemptId, req.Msg.Offset, req.Msg.Data
	if req.Msg.GetCompression() == cas.EncodingZstd {
		var err error
		data, err = cas.DecompressZstd(data, 4<<20)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}
	cur := f.logs[id]
	size := int64(len(cur))
	if off > size {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("日志不连续：已有 %d 字节，收到 offset %d", size, off))
	}
	end := off + int64(len(data))
	if end <= size {
		return connect.NewResponse(&runnerv1.AppendLogResponse{Committed: size}), nil
	}
	data = data[size-off:]
	if f.logLimit > 0 && len(cur)+len(data) > f.logLimit {
		return connect.NewResponse(&runnerv1.AppendLogResponse{Committed: size}), nil
	}
	f.logs[id] = append(cur, data...)
	return connect.NewResponse(&runnerv1.AppendLogResponse{Committed: int64(len(f.logs[id]))}), nil
}

func (f *fakeServer) Complete(_ context.Context, req *connect.Request[runnerv1.CompleteRequest]) (*connect.Response[runnerv1.CompleteResponse], error) {
	if err := f.authorize(req.Header(), req.Msg.Ref); err != nil {
		return nil, err
	}
	f.mu.Lock()
	hook := f.completeHook
	f.mu.Unlock()
	if hook != nil {
		hook(req.Msg)
	}
	f.mu.Lock()
	if err := popErr(&f.completeErrs); err != nil {
		f.mu.Unlock()
		return nil, err
	}
	f.completes = append(f.completes, req.Msg)
	// 结果只能提交一次：之后同一个 epoch 的请求都是过期的
	f.epochs[req.Msg.Ref.AttemptId] = req.Msg.Ref.Epoch + 1
	f.mu.Unlock()
	f.completed <- req.Msg
	return connect.NewResponse(&runnerv1.CompleteResponse{}), nil
}
