package runner

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/redact"
	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
)

//nolint:staticcheck // ST1005：Server 是名字，这句话原样显示在 job 的结果说明中
var errServerTooOld = errors.New("Server 版本过旧，不支持按操作签发的源码凭据，请先升级 Server")

const (
	gitRevokeTimeout        = time.Minute
	gitTokenUser            = "x-access-token"
	defaultGitURL           = "https://github.com"
	unparsableGitURL        = "（无法解析的地址，不显示）"
	maxGitConfigCountDigits = len("2147483647")
	gitCredDirName          = "git"
	gitCredFileName         = "credentials"
	ociGitCredFile          = "/kiln/git/credentials" //nolint:gosec // G101：容器内凭据文件挂载路径常量，不是凭据内容
)

type gitTokens interface {
	issueGitToken(ctx context.Context, op, repo string) (token string, expires time.Time, err error)
	revokeGitToken(ctx context.Context, op, token string) error
}

func newGitOpID() string { return rand.Text() }

func issueRetryable(err error) bool {
	return connect.CodeOf(err) == connect.CodeUnavailable && connect.IsWireError(err)
}

func gitOpSettled(err error) bool {
	if errors.Is(err, runnerkit.ErrStale) || errors.Is(err, runnerkit.ErrRevoked) {
		return true
	}
	if !connect.IsWireError(err) {
		return false
	}
	switch connect.CodeOf(err) {
	case connect.CodePermissionDenied, connect.CodeInvalidArgument, connect.CodeFailedPrecondition, connect.CodeAborted, connect.CodeInternal,
		connect.CodeUnimplemented:
		return true
	}
	return false
}

func (j *job) issueGitToken(ctx context.Context, op, repo string) (string, time.Time, error) {
	req := &runnerv1.IssueGitTokenRequest{Ref: j.spec.Ref, OpId: op, Repository: repo}
	resp, err := runnerkit.RetryWhen(ctx, rpcAttempts, issueRetryable, func() (*runnerv1.IssueGitTokenResponse, error) {
		return runnerkit.Call(ctx, j.r.c, j.r.c.RPC().IssueGitToken, req)
	})
	if err != nil {
		return "", time.Time{}, oldServerError(err)
	}
	j.log.AddSecret(resp.Token)
	return resp.Token, time.Unix(resp.ExpiresAt, 0), nil
}

func (j *job) revokeGitToken(ctx context.Context, op, token string) error {
	req := &runnerv1.RevokeGitTokenRequest{Ref: j.spec.Ref, OpId: op, Token: token}
	_, err := runnerkit.Retry(ctx, rpcAttempts, func() (*runnerv1.RevokeGitTokenResponse, error) {
		return runnerkit.Call(ctx, j.r.c, j.r.c.RPC().RevokeGitToken, req)
	})
	return oldServerError(err)
}

func oldServerError(err error) error {
	if err != nil && connect.CodeOf(err) == connect.CodeUnimplemented {
		return fmt.Errorf("%w（%w）", errServerTooOld, err)
	}
	return err
}

type gitOpLog struct {
	log *runnerkit.LogShipper
}

func (l gitOpLog) issued(op, repo, token string, expires time.Time) {
	l.log.Printf("git 凭据：签发只读 token（%s，op %s，指纹 %s，%s 到期）", repo, op, redact.Fingerprint(token), expires.UTC().Format(time.RFC3339))
}

func (l gitOpLog) issueFailed(op, repo string, err error) {
	l.log.Printf("git 凭据：签发 %s 的只读 token 失败（op %s）：%v", repo, op, err)
}

func (l gitOpLog) revoke(ctx context.Context, tokens gitTokens, op, repo, token string, expires time.Time) {
	ctx, cancel := context.WithTimeout(ctx, gitRevokeTimeout)
	defer cancel()
	if err := tokens.revokeGitToken(ctx, op, token); err != nil {
		l.revokeFailed(op, repo, token, expires, err)
		return
	}
	if token == "" {
		l.log.Printf("git 凭据：已请求 Server 关闭操作（%s，op %s；没有收到 token）", repo, op)
		return
	}
	l.log.Printf("git 凭据：已请求 Server 关闭操作、回收 token（%s，op %s，指纹 %s；GitHub 侧的吊销结果见 Server 日志）", repo, op, redact.Fingerprint(token))
}

func (l gitOpLog) revokeFailed(op, repo, token string, expires time.Time, err error) {
	fp, until := "", "没有收到 token"
	if token != "" {
		fp = "，指纹 " + redact.Fingerprint(token)
		until = expires.UTC().Format(time.RFC3339) + " 到期自然失效"
	}
	l.log.Printf("git 凭据：请求 Server 关闭操作失败（%s，op %s%s；%s）：%v", repo, op, fp, until, err)
}

type gitScope struct {
	scheme, host string
	repos        map[string]string
	task         string
}

func newGitScope(sp *runnerv1.JobSpec) gitScope {
	s := gitScope{repos: map[string]string{}, task: sp.GetSource().GetRepository()}
	base := defaultGitURL
	if u := sp.GetSource().GetCloneUrl(); isHTTPURL(u) {
		base = u
	}
	if u, err := url.Parse(base); err == nil {
		s.scheme, s.host = strings.ToLower(u.Scheme), strings.ToLower(u.Host)
	}
	for _, r := range append([]string{s.task}, sp.Repositories...) {
		if r != "" {
			s.repos[strings.ToLower(r)] = r
		}
	}
	return s
}

func (s gitScope) url() string { return s.scheme + "://" + s.host }

func (s gitScope) approve(raw string) (repo, reason string) {
	shown := safeGitURL(raw)
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Sprintf("地址 %s 无法解析，这次 git 传输不使用 Kiln 的凭据", shown)
	}
	if strings.ToLower(u.Scheme) != s.scheme || strings.ToLower(u.Host) != s.host {
		return "", fmt.Sprintf("地址 %s 不在 %s 下，这次 git 传输不使用 Kiln 的凭据", shown, s.url())
	}
	if r, ok := s.repos[repoOfPath(u.Path)]; ok {
		return r, ""
	}
	return "", fmt.Sprintf("地址 %s 不是任务仓库 %s，也不在 job 的 repositories 中，这次 git 传输不使用 Kiln 的凭据（需要时在 workflow 的 repositories 中声明）", shown, s.task)
}

func repoOfPath(p string) string {
	p = strings.TrimSuffix(strings.Trim(p, "/"), ".git")
	owner, name, ok := strings.Cut(p, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return ""
	}
	return strings.ToLower(p)
}

func safeGitURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return unparsableGitURL
	}
	repo := ""
	if u.RawPath == "" {
		repo = repoOfPath(u.Path)
	}
	if repo == "" {
		repo = "…"
	}
	return strings.ToLower(u.Scheme) + "://" + u.Host + "/" + repo
}

type gitCredOp struct {
	op      string
	repo    string
	token   string
	expires time.Time
}

type gitCred struct {
	scope    gitScope
	ops      []gitCredOp
	credDir  string
	credFile string
	tokens   gitTokens
	log      gitOpLog
}

func stepGitRepos(sp *runnerv1.JobSpec) (gitScope, []string) {
	scope := newGitScope(sp)
	if scope.scheme == "" || scope.host == "" {
		return scope, nil
	}
	seen := map[string]bool{}
	var repos []string
	add := func(r string) {
		if r == "" {
			return
		}
		key := strings.ToLower(r)
		if seen[key] {
			return
		}
		seen[key] = true
		repos = append(repos, r)
	}
	if src := sp.GetSource(); src != nil && src.Repository != "" && isHTTPURL(src.CloneUrl) {
		add(src.Repository)
	}
	for _, r := range sp.Repositories {
		add(r)
	}
	return scope, repos
}

func repoPathVariants(repo string) []string {
	var out []string
	add := func(p string) {
		out = append(out, p, p+".git")
	}
	add(repo)
	if lower := strings.ToLower(repo); lower != repo {
		add(lower)
	}
	return out
}

func openGitCred(ctx context.Context, root string, scope gitScope, repos []string, tokens gitTokens, log *runnerkit.LogShipper) (*gitCred, error) {
	g := &gitCred{
		scope:   scope,
		credDir: filepath.Join(root, gitCredDirName),
		tokens:  tokens,
		log:     gitOpLog{log: log},
	}
	rctx := context.WithoutCancel(ctx)
	for _, repo := range repos {
		op := newGitOpID()
		tok, exp, err := tokens.issueGitToken(ctx, op, repo)
		if err != nil {
			g.log.issueFailed(op, repo, err)
			if !gitOpSettled(err) {
				g.log.revoke(rctx, tokens, op, repo, "", time.Time{})
			}
			g.close()
			if connect.IsWireError(err) && connect.CodeOf(err) == connect.CodePermissionDenied {
				return nil, userErrorf("签发 %s 的只读 token 失败：%v", repo, err)
			}
			return nil, infra(classCredentials, fmt.Errorf("签发 %s 的只读 token 失败：%w", repo, err))
		}
		g.log.issued(op, repo, tok, exp)
		g.ops = append(g.ops, gitCredOp{op: op, repo: repo, token: tok, expires: exp})
	}
	var b strings.Builder
	for _, o := range g.ops {
		for _, p := range repoPathVariants(o.repo) {
			u := &url.URL{
				Scheme: scope.scheme,
				User:   url.UserPassword(gitTokenUser, o.token),
				Host:   scope.host,
				Path:   "/" + p,
			}
			b.WriteString(u.String())
			b.WriteByte('\n')
		}
	}
	if err := os.MkdirAll(g.credDir, 0o700); err != nil {
		g.close()
		return nil, infra(classPrepare, fmt.Errorf("创建 git 凭据目录：%w", err))
	}
	g.credFile = filepath.Join(g.credDir, gitCredFileName)
	if err := os.WriteFile(g.credFile, []byte(b.String()), 0o600); err != nil {
		g.close()
		return nil, infra(classPrepare, fmt.Errorf("写入 git 凭据文件：%w", err))
	}
	return g, nil
}

func (g *gitCred) repoURLs() []string {
	var urls []string
	base := g.scope.url()
	for _, o := range g.ops {
		for _, p := range repoPathVariants(o.repo) {
			urls = append(urls, base+"/"+p)
		}
	}
	return urls
}

func (g *gitCred) close() {
	if g.credDir != "" {
		_ = os.RemoveAll(g.credDir)
	}
	ops := g.ops
	g.ops = nil
	for _, o := range ops {
		g.log.revoke(context.Background(), g.tokens, o.op, o.repo, o.token, o.expires)
	}
}

type gitAccess struct {
	scope    string
	repoURLs []string
	credFile string
	goos     string
}

func gitStoreHelperFor(credFile, goos string) string {
	if goos == "windows" {
		credFile = strings.ReplaceAll(credFile, "\\", "/")
	}
	return `!f() { test "$1" != get || exec git credential-store --file=` + shQuote(credFile) + ` get; }; f`
}

func (a *gitAccess) apply(env map[string]string) {
	goos := a.goos
	if goos == "" {
		goos = runtime.GOOS
	}
	for k := range env {
		if k == "GIT_ASKPASS" || k == "SSH_ASKPASS" || (goos == "windows" && (strings.EqualFold(k, "GIT_ASKPASS") || strings.EqualFold(k, "SSH_ASKPASS"))) {
			delete(env, k)
		}
	}
	env["GIT_CONFIG_NOSYSTEM"] = "1"
	env["GIT_TERMINAL_PROMPT"] = "0"
	var kv [][2]string
	if a.scope != "" {
		kv = append(kv,
			[2]string{"credential." + a.scope + ".useHttpPath", "true"},
			[2]string{"credential." + a.scope + ".helper", ""},
		)
	}
	if a.credFile != "" {
		helper := gitStoreHelperFor(a.credFile, goos)
		for _, u := range a.repoURLs {
			kv = append(kv, [2]string{"credential." + u + ".helper", helper})
		}
	}
	kv = append(kv, [2]string{"core.askPass", ""})
	appendGitConfig(env, kv)
}

func appendGitConfig(env map[string]string, kv [][2]string) {
	n, ok := gitConfigCount(env["GIT_CONFIG_COUNT"])
	if !ok {
		return
	}
	for _, p := range kv {
		env["GIT_CONFIG_KEY_"+strconv.Itoa(n)] = p[0]
		env["GIT_CONFIG_VALUE_"+strconv.Itoa(n)] = p[1]
		n++
	}
	env["GIT_CONFIG_COUNT"] = strconv.Itoa(n)
}

// gitConfigCount 按 git config.c（strtoul 十进制，允许前导空白与符号，拒绝非数字或超过 INT_MAX）解析 GIT_CONFIG_COUNT。
func gitConfigCount(s string) (int, bool) {
	d := strings.TrimLeft(s, " \t\n\v\f\r")
	neg := false
	if d != "" && (d[0] == '+' || d[0] == '-') {
		neg, d = d[0] == '-', d[1:]
	}
	if d == "" {
		return 0, s == ""
	}
	if strings.Trim(d, "0123456789") != "" {
		return 0, false
	}
	d = strings.TrimLeft(d, "0")
	if d == "" {
		return 0, true
	}
	if neg || len(d) > maxGitConfigCountDigits {
		return 0, false
	}
	n, err := strconv.Atoi(d)
	if err != nil || n > math.MaxInt32 {
		return 0, false
	}
	return n, true
}
