package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/cas"
)

// casSig 是 fakeServer 签发的"预签名"参数。
func casSig(method, digest string) string {
	return casSigGen(method, digest, 0)
}

func casSigGen(method, digest string, gen int) string {
	key := "fake-cas:" + method + ":" + digest
	if gen > 0 {
		key += ":" + strconv.Itoa(gen)
	}
	s := sha256.Sum256([]byte(key))
	return hex.EncodeToString(s[:8])
}

func (f *fakeServer) checkCASSig(method, digest, sig string) bool {
	f.mu.Lock()
	gen := f.casSigGen
	f.mu.Unlock()
	sigMethod := http.MethodPut
	if method == http.MethodGet {
		sigMethod = http.MethodGet
	}
	return sig == casSigGen(sigMethod, digest, gen)
}

func (f *fakeServer) serveCAS(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	maxBody := f.casMaxBody
	f.mu.Unlock()
	if maxBody > 0 && r.ContentLength > maxBody {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		_, _ = io.WriteString(w, "<title>413 Payload Too Large</title><hr><center>cloudflare</center>")
		return
	}
	d := r.PathValue("digest")
	if !f.checkCASSig(r.Method, d, r.URL.Query().Get("sig")) {
		http.Error(w, "bad signature", http.StatusForbidden)
		return
	}
	f.mu.Lock()
	f.casMethods = append(f.casMethods, r.Method)
	f.mu.Unlock()
	uploadID := r.URL.Query().Get(cas.UploadQueryParam)
	switch {
	case r.Method == http.MethodPut:
		f.serveCASPut(w, r, d)
	case r.Method == http.MethodPost:
		f.serveCASCreateUpload(w, r, d)
	case r.Method == http.MethodHead && uploadID != "":
		f.serveCASUploadOffset(w, r, d, uploadID)
	case r.Method == http.MethodPatch && uploadID != "":
		f.serveCASAppendUpload(w, r, d, uploadID)
	case r.Method == http.MethodGet:
		f.mu.Lock()
		b, ok := f.blobs[d]
		f.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (f *fakeServer) serveCASPut(w http.ResponseWriter, r *http.Request, d string) {
	f.mu.Lock()
	hook := f.putHook
	f.mu.Unlock()
	if hook != nil {
		if code := hook(d); code != 0 {
			_, _ = io.Copy(io.Discard, r.Body)
			http.Error(w, "injected failure", code)
			return
		}
	}
	b, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	useZstd, ok := cas.ParseContentEncoding(r.Header.Values("Content-Encoding"))
	if !ok {
		http.Error(w, "bad encoding", http.StatusUnsupportedMediaType)
		return
	}
	if useZstd {
		b, err = cas.DecompressZstd(b, cas.MaxChunkSize)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	if cas.Digest(b) != d {
		http.Error(w, "digest mismatch", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.casPutEncodings = append(f.casPutEncodings, r.Header.Get("Content-Encoding"))
	f.blobs[d] = b
	f.putCalls++
	f.mu.Unlock()
	w.WriteHeader(http.StatusCreated)
}

func (f *fakeServer) serveCASCreateUpload(w http.ResponseWriter, r *http.Request, d string) {
	w.Header().Set("Cache-Control", "no-store")
	total, err := strconv.ParseInt(r.Header.Get(cas.HeaderUploadLength), 10, 64)
	if err != nil || total < 0 {
		http.Error(w, "bad length", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	existing, ok := f.blobs[d]
	f.mu.Unlock()
	if ok {
		if int64(len(existing)) != total {
			http.Error(w, "size mismatch", http.StatusBadRequest)
			return
		}
		w.Header().Set(cas.HeaderUploadOffset, strconv.FormatInt(total, 10))
		w.Header().Set(cas.HeaderUploadComplete, cas.UploadCompleteValue)
		w.WriteHeader(http.StatusOK)
		return
	}
	id, err := f.casUploads.CreateUpload(r.Context(), d, total)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set(cas.HeaderUploadID, id)
	w.Header().Set(cas.HeaderUploadOffset, "0")
	w.WriteHeader(http.StatusCreated)
}

func (f *fakeServer) serveCASUploadOffset(w http.ResponseWriter, r *http.Request, d, uploadID string) {
	w.Header().Set("Cache-Control", "no-store")
	expectedSize, ok := cas.ParseUploadSize(uploadID)
	if !ok {
		http.Error(w, "bad upload id", http.StatusBadRequest)
		return
	}
	off, total, err := f.casUploads.UploadOffset(r.Context(), d, uploadID)
	if err == nil {
		w.Header().Set(cas.HeaderUploadOffset, strconv.FormatInt(off, 10))
		w.Header().Set(cas.HeaderUploadLength, strconv.FormatInt(total, 10))
		w.WriteHeader(http.StatusOK)
		return
	}
	if errors.Is(err, cas.ErrUploadNotFound) {
		f.mu.Lock()
		b, exists := f.blobs[d]
		f.mu.Unlock()
		if exists && int64(len(b)) == expectedSize {
			w.Header().Set(cas.HeaderUploadOffset, strconv.FormatInt(expectedSize, 10))
			w.Header().Set(cas.HeaderUploadLength, strconv.FormatInt(expectedSize, 10))
			w.Header().Set(cas.HeaderUploadComplete, cas.UploadCompleteValue)
			w.WriteHeader(http.StatusOK)
			return
		}
	}
	http.NotFound(w, r)
}

func (f *fakeServer) serveCASAppendUpload(w http.ResponseWriter, r *http.Request, d, uploadID string) {
	w.Header().Set("Cache-Control", "no-store")
	off, err := strconv.ParseInt(r.Header.Get(cas.HeaderUploadOffset), 10, 64)
	if err != nil {
		_ = f.casUploads.AbortUpload(r.Context(), d, uploadID)
		http.Error(w, "bad offset", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	hook := f.patchHook
	f.patchCalls++
	f.mu.Unlock()
	if hook != nil && hook(w, r, d, uploadID, off) {
		return
	}
	if newOff, complete, ok := f.commitCASAppend(w, r, d, uploadID, off); ok {
		f.writeCASAppendResponse(w, newOff, complete)
	}
}

func (f *fakeServer) commitCASAppend(w http.ResponseWriter, r *http.Request, d, uploadID string, off int64) (int64, bool, bool) {
	prevOff, _, _ := f.casUploads.UploadOffset(r.Context(), d, uploadID)
	newOff, complete, err := f.casUploads.AppendUpload(r.Context(), d, uploadID, off, r.ContentLength, r.Body)
	if newOff > prevOff {
		f.mu.Lock()
		f.patchBytes += newOff - prevOff
		f.mu.Unlock()
	}
	if err != nil {
		if oe, ok := errors.AsType[*cas.UploadOffsetError](err); ok {
			w.Header().Set(cas.HeaderUploadOffset, strconv.FormatInt(oe.Current, 10))
			http.Error(w, oe.Error(), http.StatusConflict)
			return newOff, false, false
		}
		if errors.Is(err, cas.ErrUploadNotFound) {
			http.Error(w, err.Error(), http.StatusNotFound)
			return newOff, false, false
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return newOff, false, false
	}
	if complete {
		rc, _, gerr := f.casUploads.Get(r.Context(), d)
		if gerr != nil {
			http.Error(w, gerr.Error(), http.StatusInternalServerError)
			return newOff, false, false
		}
		b, rerr := io.ReadAll(rc)
		_ = rc.Close()
		if rerr != nil {
			http.Error(w, rerr.Error(), http.StatusInternalServerError)
			return newOff, false, false
		}
		f.mu.Lock()
		f.blobs[d] = b
		f.putCalls++
		f.mu.Unlock()
		return newOff, true, true
	}
	return newOff, false, true
}

func (f *fakeServer) writeCASAppendResponse(w http.ResponseWriter, newOff int64, complete bool) {
	w.Header().Set(cas.HeaderUploadOffset, strconv.FormatInt(newOff, 10))
	if complete {
		w.Header().Set(cas.HeaderUploadComplete, cas.UploadCompleteValue)
		w.WriteHeader(http.StatusCreated)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// fakeGitKey 是签发登记中操作的键（与 Server 的 gitcred 相同）。
type fakeGitKey struct {
	attempt, epoch int64
	op             string
}

func fakeKey(ref *runnerv1.AttemptRef, op string) fakeGitKey {
	return fakeGitKey{attempt: ref.GetAttemptId(), epoch: ref.GetEpoch(), op: op}
}

// fakeGitOp 是签发登记中的一个操作（与 Server 的 gitcred 相同的规则：每个操作至多一枚 token，关闭是终态，关闭之后不再交出）。
type fakeGitOp struct {
	repo   string
	token  string
	closed bool
	// revoked 表示 token 已吊销（吊销后 gitHTTP 拒绝使用）。
	revoked bool
}

func (f *fakeServer) IssueGitToken(ctx context.Context, req *connect.Request[runnerv1.IssueGitTokenRequest]) (*connect.Response[runnerv1.IssueGitTokenResponse], error) {
	if err := f.authorize(req.Header(), req.Msg.Ref); err != nil {
		return nil, err
	}
	m := req.Msg
	key := fakeKey(m.Ref, m.OpId)
	f.mu.Lock()
	f.issues = append(f.issues, m)
	f.gitEvents = append(f.gitEvents, "issue "+m.OpId)
	if f.legacy || f.legacyGit {
		f.mu.Unlock()
		return nil, fakeNotFound(ctx)
	}
	if err := popErr(&f.issueErrs); err != nil {
		f.mu.Unlock()
		return nil, err
	}
	spec := f.specs[m.Ref.AttemptId]
	allowed := spec != nil && strings.EqualFold(m.Repository, spec.GetSource().GetRepository())
	for _, r := range spec.GetRepositories() {
		allowed = allowed || strings.EqualFold(m.Repository, r)
	}
	o := f.gitOps[key]
	switch {
	case !allowed:
		f.mu.Unlock()
		return nil, connect.NewError(connect.CodePermissionDenied, fmt.Errorf("仓库 %q 不是任务仓库，也不在 repositories 中", m.Repository))
	case o != nil && o.closed:
		f.mu.Unlock()
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("操作已关闭"))
	case o != nil && !strings.EqualFold(o.repo, m.Repository):
		f.mu.Unlock()
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("同一操作换了仓库"))
	case o == nil:
		o = &fakeGitOp{repo: m.Repository}
		f.gitOps[key] = o
	}
	hook, ctxHook := f.issueHook, f.issueCtxHook
	f.mu.Unlock()
	if hook != nil {
		hook(m)
	}
	if ctxHook != nil {
		if err := ctxHook(ctx, m); err != nil {
			return nil, err
		}
	}
	f.mu.Lock()
	if o.closed {
		// 签发期间操作被关闭：不交出（与 Server 相同）
		f.mu.Unlock()
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("操作已关闭"))
	}
	if o.token == "" {
		f.gitTokenSeq++
		o.token = fmt.Sprintf("ghs_fake%04d_%s", f.gitTokenSeq, strings.Repeat("x", 20))
	}
	tok, sent := o.token, f.issueSentHook
	lost := f.issueLost > 0
	if lost {
		f.issueLost--
	}
	garbled := !lost && f.issueGarbled > 0
	if garbled {
		f.issueGarbled--
	}
	proxy401 := !lost && !garbled && f.issueProxy401 > 0
	if proxy401 {
		f.issueProxy401--
	}
	f.mu.Unlock()
	if lost {
		setFault(ctx, faultDrop)
		return nil, connect.NewError(connect.CodeInternal, errors.New("响应丢失（transport 不会把它交给客户端）"))
	}
	if garbled {
		// token 已经登记在操作上，回复的正文被改坏：客户端解码失败（本地合成的错误）
		setFault(ctx, faultGarble)
	}
	if proxy401 {
		// token 已经登记在操作上，代理却回复普通的 401：客户端合成 Unauthenticated（不是 wire error）
		setFault(ctx, faultProxy401)
	}
	if sent != nil {
		sent(m)
	}
	return connect.NewResponse(&runnerv1.IssueGitTokenResponse{Token: tok, ExpiresAt: time.Now().Add(time.Hour).Unix()}), nil
}

func (f *fakeServer) RevokeGitToken(ctx context.Context, req *connect.Request[runnerv1.RevokeGitTokenRequest]) (*connect.Response[runnerv1.RevokeGitTokenResponse], error) {
	if err := f.authorize(req.Header(), req.Msg.Ref); err != nil {
		return nil, err
	}
	m := req.Msg
	f.mu.Lock()
	f.revokes = append(f.revokes, m)
	f.gitEvents = append(f.gitEvents, "revoke "+m.OpId)
	if f.legacy || f.legacyGit {
		f.mu.Unlock()
		return nil, fakeNotFound(ctx)
	}
	key := fakeKey(m.Ref, m.OpId)
	o := f.gitOps[key]
	if o == nil {
		o = &fakeGitOp{}
		f.gitOps[key] = o
	}
	o.closed, o.revoked = true, true
	hook := f.revokeHook
	f.mu.Unlock()
	if hook != nil {
		hook(m)
	}
	return connect.NewResponse(&runnerv1.RevokeGitTokenResponse{}), nil
}

// gitTokenValid 判断 tok 是不是签发给仓库 repo、还没有吊销的 token（gitHTTP 据此认证）。
func (f *fakeServer) gitTokenValid(tok, repo string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, o := range f.gitOps {
		if o.token == tok {
			return !o.revoked && strings.EqualFold(o.repo, repo)
		}
	}
	return false
}

// fakeGitOpState 是签发登记中一个操作的快照。
type fakeGitOpState struct {
	op, repo, token string
	revoked         bool
}

// gitOpStates 返回签发过 token 的操作（按 token 排序：签发顺序）。
func (f *fakeServer) gitOpStates() []fakeGitOpState {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeGitOpState
	for k, o := range f.gitOps {
		if o.token != "" {
			out = append(out, fakeGitOpState{op: k.op, repo: o.repo, token: o.token, revoked: o.revoked})
		}
	}
	slices.SortFunc(out, func(a, b fakeGitOpState) int { return strings.Compare(a.token, b.token) })
	return out
}

// revokeRequests、issueRequests 返回收到的 RevokeGitToken、IssueGitToken 请求。
func (f *fakeServer) revokeRequests() []*runnerv1.RevokeGitTokenRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.revokes)
}

// eventIndex 返回事件 ev 第一次出现的位置（没有时为 -1）。
func (f *fakeServer) eventIndex(ev string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Index(f.gitEvents, ev)
}

func (f *fakeServer) issueRequests() []*runnerv1.IssueGitTokenRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.issues)
}

func (f *fakeServer) PrepareUpload(_ context.Context, req *connect.Request[runnerv1.PrepareUploadRequest]) (*connect.Response[runnerv1.PrepareUploadResponse], error) {
	if err := f.authorize(req.Header(), req.Msg.Ref); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	resp := &runnerv1.PrepareUploadResponse{ChunkSize: f.casChunkSize, SupportsZstd: f.casSupportsZstd}
	for _, b := range req.Msg.Blobs {
		if !cas.ValidDigest(b.Digest) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("无效的 digest %q", b.Digest))
		}
		if _, ok := f.blobs[b.Digest]; ok {
			continue // 已有的对象不需要上传
		}
		// 相对地址：由 Runner 补全为 Server 地址
		resp.Uploads = append(resp.Uploads, &runnerv1.UploadTarget{Digest: b.Digest, Url: "/cas/" + b.Digest + "?sig=" + casSigGen(http.MethodPut, b.Digest, f.casSigGen)})
	}
	return connect.NewResponse(resp), nil
}

func (f *fakeServer) PrepareDownload(ctx context.Context, req *connect.Request[runnerv1.PrepareDownloadRequest]) (*connect.Response[runnerv1.PrepareDownloadResponse], error) {
	if err := f.authorize(req.Header(), req.Msg.Ref); err != nil {
		return nil, err
	}
	f.mu.Lock()
	hook := f.prepareDownloadHook
	f.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, req.Msg); err != nil {
			return nil, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	resp := &runnerv1.PrepareDownloadResponse{}
	for _, d := range req.Msg.Digests {
		if _, ok := f.blobs[d]; !ok {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("对象 %s 不存在", d))
		}
		// 绝对地址：Runner 原样使用
		resp.Downloads = append(resp.Downloads, &runnerv1.UploadTarget{Digest: d, Url: f.srv.URL + "/cas/" + d + "?sig=" + casSig(http.MethodGet, d)})
	}
	return connect.NewResponse(resp), nil
}
