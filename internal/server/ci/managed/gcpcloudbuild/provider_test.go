package gcpcloudbuild_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloudbuild"
	"github.com/hewenyu/kilnflow.dev/internal/fakecloudbuild"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/managed"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/managed/gcpcloudbuild"
)

const (
	region      = "us-central1"
	image       = "us-docker.pkg.dev/kiln/runner/kiln-runner@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	serverURL   = "https://kiln.example.com"
	attemptTok  = "kat_attempt-secret-0123456789"
	execTimeout = 90 * time.Minute
)

func baseConfig() map[string]any {
	return map[string]any{"project": fakecloudbuild.Project, "region": region, "runner_image": image}
}

func setup(t *testing.T, cfg map[string]any) (*gcpcloudbuild.Provider, *fakecloudbuild.Server) {
	t.Helper()
	f := fakecloudbuild.New()
	t.Cleanup(f.Close)
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	p, err := gcpcloudbuild.NewWithOptions(raw, f.KeyJSON(), cloudbuild.Options{
		APIBase: f.URL, TokenURL: f.TokenURL, HTTPClient: f.Client(), Backoff: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	return p, f
}

func submission(tag string) managed.Submission {
	return managed.Submission{Tag: tag, ServerURL: serverURL, Token: attemptTok, Timeout: execTimeout}
}

func TestSubmitBuildsOneStepRunner(t *testing.T) {
	t.Parallel()
	cfg := baseConfig()
	cfg["machine_type"] = "E2_HIGHCPU_8"
	cfg["service_account"] = "projects/" + fakecloudbuild.Project + "/serviceAccounts/runner@x.iam.gserviceaccount.com"
	cfg["logging"] = gcpcloudbuild.LoggingCloudLogging
	p, f := setup(t, cfg)
	tag := managed.TagFor(42, 3)
	got, err := p.Submit(t.Context(), submission(tag))
	if err != nil {
		t.Fatal(err)
	}
	builds := f.Builds()
	if len(builds) != 1 {
		t.Fatalf("创建了 %d 个 build", len(builds))
	}
	b := builds[0]
	if got.ExternalID != b.ID || got.URL != b.LogURL || got.URL == "" {
		t.Fatalf("Submitted = %+v，build %s %s", got, b.ID, b.LogURL)
	}
	if len(b.Steps) != 1 {
		t.Fatalf("steps = %+v", b.Steps)
	}
	st := b.Steps[0]
	wantEnv := []string{"KILN_SERVER=" + serverURL, "KILN_ATTEMPT_TOKEN=" + attemptTok, "KILN_RUNNER_DIR=/workspace/.kiln"}
	switch {
	case st.Name != image:
		t.Errorf("step name = %q", st.Name)
	case !slices.Equal(st.Args, []string{"attempt"}):
		t.Errorf("args = %q", st.Args)
	case !slices.Equal(st.Env, wantEnv):
		t.Errorf("env = %q", st.Env)
	case !slices.Equal(b.Tags, []string{"kiln", tag}):
		t.Errorf("tags = %q", b.Tags)
	case b.Timeout != "5400s":
		t.Errorf("timeout = %q", b.Timeout)
	case b.QueueTTL != cloudbuild.Duration(gcpcloudbuild.QueueTTL):
		t.Errorf("queueTtl = %q", b.QueueTTL)
	case b.ServiceAccount != cfg["service_account"]:
		t.Errorf("serviceAccount = %q", b.ServiceAccount)
	case b.Options == nil || b.Options.MachineType != "E2_HIGHCPU_8" || b.Options.Logging != "CLOUD_LOGGING_ONLY":
		t.Errorf("options = %+v", b.Options)
	}
}

func TestLifecycleObservation(t *testing.T) {
	t.Parallel()
	p, f := setup(t, baseConfig())
	tag := managed.TagFor(1, 1)
	sub, err := p.Submit(t.Context(), submission(tag))
	if err != nil {
		t.Fatal(err)
	}
	steps := []struct {
		set   string
		state managed.State
		end   managed.End
	}{
		{"", managed.StateQueued, ""},
		{cloudbuild.StatusWorking, managed.StateRunning, ""},
		{cloudbuild.StatusSuccess, managed.StateEnded, managed.EndExited},
	}
	for _, s := range steps {
		if s.set != "" {
			f.Set(sub.ExternalID, fakecloudbuild.State{Status: s.set})
		}
		for _, id := range []string{sub.ExternalID, ""} {
			o, err := p.Observe(t.Context(), tag, id)
			if err != nil {
				t.Fatal(err)
			}
			if o.State != s.state || o.End != s.end || o.ExternalID != sub.ExternalID || o.URL != sub.URL {
				t.Fatalf("%s（externalID %q）：Observation = %+v", s.set, id, o)
			}
		}
	}
}

func TestEndMapping(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		st         fakecloudbuild.State
		state      managed.State
		end        managed.End
		detailHas  string
		wantErrMsg bool
	}{
		{"pending", fakecloudbuild.State{Status: "PENDING"}, managed.StateQueued, "", "", false},
		{"success", fakecloudbuild.State{Status: "SUCCESS"}, managed.StateEnded, managed.EndExited, "", false},
		{"step 非零退出", fakecloudbuild.State{Status: "FAILURE", FailureType: "USER_BUILD_STEP", FailureDetail: "Build step failure: exit status 3", ExitCode: 3}, managed.StateEnded, managed.EndExited, "退出码 3", false},
		{"step 没有运行（拉不到镜像）", fakecloudbuild.State{Status: "FAILURE", FailureType: "USER_BUILD_STEP", FailureDetail: "failed to pull image"}, managed.StateEnded, managed.EndFailed, "failed to pull image", false},
		{"取源失败", fakecloudbuild.State{Status: "FAILURE", FailureType: "FETCH_SOURCE_FAILED", FailureDetail: "fetch failed"}, managed.StateEnded, managed.EndFailed, "FETCH_SOURCE_FAILED fetch failed", false},
		{"失败没有原因", fakecloudbuild.State{Status: "FAILURE", ExitCode: 1}, managed.StateEnded, managed.EndFailed, "", false},
		{"平台内部错误", fakecloudbuild.State{Status: "INTERNAL_ERROR", StatusDetail: "backend exploded"}, managed.StateEnded, managed.EndFailed, "backend exploded", false},
		{"超时", fakecloudbuild.State{Status: "TIMEOUT"}, managed.StateEnded, managed.EndTimedOut, "", false},
		{"取消", fakecloudbuild.State{Status: "CANCELLED"}, managed.StateEnded, managed.EndCancelled, "", false},
		{"排队过期", fakecloudbuild.State{Status: "EXPIRED"}, managed.StateEnded, managed.EndExpired, "", false},
		{"STATUS_UNKNOWN", fakecloudbuild.State{Status: "STATUS_UNKNOWN"}, "", "", "", true},
		{"新的状态", fakecloudbuild.State{Status: "PAUSED"}, "", "", "", true},
	}
	p, f := setup(t, baseConfig())
	for i, tt := range tests {
		sub, err := p.Submit(t.Context(), submission(managed.TagFor(int64(i+1), 1)))
		if err != nil {
			t.Fatal(err)
		}
		f.Set(sub.ExternalID, tt.st)
		o, err := p.Observe(t.Context(), "", sub.ExternalID)
		if tt.wantErrMsg {
			if err == nil {
				t.Errorf("%s：无法识别的状态应当报错，得到 %+v", tt.name, o)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s：%v", tt.name, err)
		}
		if o.State != tt.state || o.End != tt.end || !strings.Contains(o.Detail, tt.detailHas) {
			t.Errorf("%s：Observation = %+v，期望 %s/%s 且 Detail 含 %q", tt.name, o, tt.state, tt.end, tt.detailHas)
		}
	}
}

func TestSubmitRejected(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status int
		code   string
	}{
		{http.StatusBadRequest, "INVALID_ARGUMENT"},
		{http.StatusBadRequest, "FAILED_PRECONDITION"},
		{http.StatusUnauthorized, "UNAUTHENTICATED"},
		{http.StatusForbidden, "PERMISSION_DENIED"},
		{http.StatusNotFound, "NOT_FOUND"},
		{http.StatusTooManyRequests, "RESOURCE_EXHAUSTED"},
	} {
		p, f := setup(t, baseConfig())
		f.RejectNextCreate(tc.status, tc.code, "rejected: "+attemptTok)
		_, err := p.Submit(t.Context(), submission(managed.TagFor(1, 1)))
		if _, ok := errors.AsType[*managed.RejectedError](err); !ok {
			t.Errorf("%d %s：err = %v，期望 RejectedError", tc.status, tc.code, err)
		}
		if err != nil && strings.Contains(err.Error(), attemptTok) {
			t.Errorf("%d %s：错误含 attempt token：%v", tc.status, tc.code, err)
		}
		if n := len(f.Builds()); n != 0 {
			t.Errorf("%d %s：不应创建 build", tc.status, tc.code)
		}
	}
}

func TestSubmitUncertainIsNotRejected(t *testing.T) {
	t.Parallel()
	for name, inject := range map[string]func(*fakecloudbuild.Server){
		"已创建后断开":      func(f *fakecloudbuild.Server) { f.DropNextCreate() },
		"已创建后 503":    func(f *fakecloudbuild.Server) { f.FailNextCreateAfterApply(http.StatusServiceUnavailable) },
		"已创建后 500":    func(f *fakecloudbuild.Server) { f.FailNextCreateAfterApply(http.StatusInternalServerError) },
		"已创建且延迟可见后断开": func(f *fakecloudbuild.Server) { f.SetListLag(2); f.DropNextCreate() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, f := setup(t, baseConfig())
			inject(f)
			tag := managed.TagFor(9, 2)
			_, err := p.Submit(t.Context(), submission(tag))
			if err == nil {
				t.Fatal("应当报错")
			}
			if _, ok := errors.AsType[*managed.RejectedError](err); ok {
				t.Fatalf("结果不明不能是 RejectedError：%v", err)
			}
			if strings.Contains(err.Error(), attemptTok) {
				t.Fatalf("错误含 attempt token：%v", err)
			}
			if n := f.Count(http.MethodPost, "/builds"); n != 1 {
				t.Fatalf("创建请求 %d 次，期望 1", n)
			}
			var o managed.Observation
			for range 3 {
				if o, err = p.Observe(t.Context(), tag, ""); err != nil {
					t.Fatal(err)
				}
				if o.State != managed.StateAbsent {
					break
				}
			}
			builds := f.Builds()
			if o.State != managed.StateQueued || len(builds) != 1 || o.ExternalID != builds[0].ID {
				t.Fatalf("按标记应找到已创建的 build：%+v", o)
			}
		})
	}
}

func TestObserveByTagWhileListLags(t *testing.T) {
	t.Parallel()
	p, f := setup(t, baseConfig())
	f.SetListLag(1)
	f.DropNextCreate()
	tag := managed.TagFor(3, 1)
	if _, err := p.Submit(t.Context(), submission(tag)); err == nil {
		t.Fatal("应当报错")
	}
	o, err := p.Observe(t.Context(), tag, "")
	if err != nil || o.State != managed.StateAbsent {
		t.Fatalf("列表还看不到时 = %+v, %v，期望 absent", o, err)
	}
	o, err = p.Observe(t.Context(), tag, "")
	if err != nil || o.State != managed.StateQueued {
		t.Fatalf("列表可见后 = %+v, %v，期望 queued", o, err)
	}
}

func TestSubmitFailuresBeforeSending(t *testing.T) {
	t.Parallel()
	p, f := setup(t, baseConfig())
	bad := []managed.Submission{
		{Tag: "", ServerURL: serverURL, Token: attemptTok, Timeout: time.Hour},
		{Tag: "-x", ServerURL: serverURL, Token: attemptTok, Timeout: time.Hour},
		{Tag: "kiln", ServerURL: serverURL, Token: attemptTok, Timeout: time.Hour},
		{Tag: "kiln-a1-e1", Token: attemptTok, Timeout: time.Hour},
		{Tag: "kiln-a1-e1", ServerURL: serverURL, Timeout: time.Hour},
		{Tag: "kiln-a1-e1", ServerURL: serverURL, Token: attemptTok},
	}
	for _, s := range bad {
		_, err := p.Submit(t.Context(), s)
		if _, ok := errors.AsType[*managed.RejectedError](err); !ok {
			t.Errorf("Submit(%+v) = %v，期望 RejectedError", s, err)
		}
	}
	f.FailNextToken(http.StatusBadRequest, 1)
	_, err := p.Submit(t.Context(), submission("kiln-a1-e1"))
	if _, ok := errors.AsType[*managed.RejectedError](err); !ok {
		t.Errorf("拿不到 access token 时 = %v，期望 RejectedError", err)
	}
	if n := f.Count(http.MethodPost, "/builds"); n != 0 {
		t.Errorf("不应发出创建请求：%d 次", n)
	}
}

func TestSubmitConflictIsUncertain(t *testing.T) {
	t.Parallel()
	p, f := setup(t, baseConfig())
	f.RejectNextCreate(http.StatusConflict, "ABORTED", "aborted")
	_, err := p.Submit(t.Context(), submission("kiln-a1-e1"))
	if err == nil {
		t.Fatal("应当报错")
	}
	if _, ok := errors.AsType[*managed.RejectedError](err); ok {
		t.Fatalf("409 不能确定没有创建：%v", err)
	}
}

func TestObserveAbsent(t *testing.T) {
	t.Parallel()
	p, f := setup(t, baseConfig())
	f.Insert(region, "kiln-a2-e1")
	for _, tc := range []struct{ tag, id string }{{"kiln-a1-e1", ""}, {"kiln-a1-e1", "00000000-0000-0000-0000-000000000000"}} {
		o, err := p.Observe(t.Context(), tc.tag, tc.id)
		if err != nil {
			t.Fatal(err)
		}
		if o.State != managed.StateAbsent {
			t.Fatalf("Observe(%q, %q) = %+v，期望 absent", tc.tag, tc.id, o)
		}
	}
}

func TestObserveByTagRejectsAmbiguous(t *testing.T) {
	t.Parallel()
	p, f := setup(t, baseConfig())
	oldBuild := f.Insert(region, "kiln", "kiln-a5-e1")
	f.Set(oldBuild, fakecloudbuild.State{Status: "FAILURE"})
	curBuild := f.Insert(region, "kiln", "kiln-a5-e1")
	f.Set(curBuild, fakecloudbuild.State{Status: "WORKING"})
	o, err := p.Observe(t.Context(), "kiln-a5-e1", "")
	if err == nil {
		t.Fatalf("同标记存在多个 build 时应报错而非选定旧构建：Observation = %+v", o)
	}
	if !strings.Contains(err.Error(), "2 个 Cloud Build") {
		t.Fatalf("err = %v，期望说明查到多个 Cloud Build", err)
	}
}

func TestCancel(t *testing.T) {
	t.Parallel()
	p, f := setup(t, baseConfig())
	queued, err := p.Submit(t.Context(), submission("kiln-a1-e1"))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Cancel(t.Context(), queued.ExternalID); err != nil {
		t.Fatal(err)
	}
	if o, _ := p.Observe(t.Context(), "", queued.ExternalID); o.End != managed.EndCancelled {
		t.Fatalf("取消后 = %+v", o)
	}
	done, err := p.Submit(t.Context(), submission("kiln-a2-e1"))
	if err != nil {
		t.Fatal(err)
	}
	f.Set(done.ExternalID, fakecloudbuild.State{Status: "SUCCESS"})
	if err := p.Cancel(t.Context(), done.ExternalID); err != nil {
		t.Fatalf("已经结束时应返回 nil：%v", err)
	}
	if err := p.Cancel(t.Context(), "00000000-0000-0000-0000-000000000000"); err != nil {
		t.Fatalf("不存在时应返回 nil：%v", err)
	}
	running, err := p.Submit(t.Context(), submission("kiln-a3-e1"))
	if err != nil {
		t.Fatal(err)
	}
	f.Set(running.ExternalID, fakecloudbuild.State{Status: "WORKING"})
	f.FailNext(http.MethodPost, http.StatusBadRequest, 1)
	if err := p.Cancel(t.Context(), running.ExternalID); err == nil {
		t.Fatal("被拒绝且仍在执行时应当报错")
	}
	f.FailNext(http.MethodPost, http.StatusServiceUnavailable, 1)
	if err := p.Cancel(t.Context(), running.ExternalID); err != nil {
		t.Fatalf("暂时性错误应重试：%v", err)
	}
}

func TestParseConfig(t *testing.T) {
	t.Parallel()
	sa := "projects/p/serviceAccounts/runner@p.iam.gserviceaccount.com"
	with := func(kv ...any) map[string]any {
		c := baseConfig()
		for i := 0; i < len(kv); i += 2 {
			k, _ := kv[i].(string)
			if kv[i+1] == nil {
				delete(c, k)
			} else {
				c[k] = kv[i+1]
			}
		}
		return c
	}
	valid := []map[string]any{
		baseConfig(),
		with("region", "global"),
		with("machine_type", "E2_MEDIUM"),
		with("service_account", sa, "logging", "CLOUD_LOGGING_ONLY"),
		with("service_account", sa, "logging", "NONE"),
		with("service_account", sa, "logs_bucket", "gs://my-logs"),
		with("service_account", sa, "logging", "GCS_ONLY", "logs_bucket", "gs://my-logs/kiln"),
	}
	for _, c := range valid {
		raw, _ := json.Marshal(c)
		if _, err := gcpcloudbuild.ParseConfig(raw); err != nil {
			t.Errorf("%s：%v", raw, err)
		}
	}
	invalid := map[string]map[string]any{
		"缺 project":         with("project", nil),
		"缺 region":          with("region", nil),
		"缺 runner_image":    with("runner_image", nil),
		"镜像用 tag":           with("runner_image", "ghcr.io/x/kiln-runner:v1"),
		"镜像 digest 太短":      with("runner_image", "ghcr.io/x/kiln-runner@sha256:abc"),
		"镜像 tag 加错的算法":      with("runner_image", "ghcr.io/x/kiln-runner@sha512:"+strings.Repeat("a", 64)),
		"未知字段":              with("token_uri", "https://x"),
		"机型无效":              with("machine_type", "N2_HUGE"),
		"服务账号格式":            with("service_account", "runner@p.iam.gserviceaccount.com", "logging", "NONE"),
		"服务账号没有日志设置":        with("service_account", sa),
		"服务账号 + LEGACY":     with("service_account", sa, "logging", "LEGACY"),
		"logging 无效":        with("logging", "STDOUT"),
		"bucket 格式":         with("logs_bucket", "my-logs"),
		"CLOUD_LOGGING + 桶": with("logging", "CLOUD_LOGGING_ONLY", "logs_bucket", "gs://my-logs"),
		"project 带斜杠":       with("project", "a/b"),
		"region 带斜杠":        with("region", "us/central1"),
	}
	for name, c := range invalid {
		raw, _ := json.Marshal(c)
		if _, err := gcpcloudbuild.ParseConfig(raw); err == nil {
			t.Errorf("%s：%s 应当报错", name, raw)
		}
	}
	for _, raw := range []string{
		"", "null", "[]", `{"project":"p"} {}`,
		fmt.Sprintf(`{"Project":"demo-project-1","region":"us-central1","runner_image":%q}`, image),
		fmt.Sprintf(`{"project":"demo-project-1","Project":"demo-project-2","region":"us-central1","runner_image":%q}`, image),
		fmt.Sprintf(`{"project":"demo-project-1","project":"demo-project-2","region":"us-central1","runner_image":%q}`, image),
		fmt.Sprintf(`{"project":123,"region":"us-central1","runner_image":%q}`, image),
	} {
		if _, err := gcpcloudbuild.ParseConfig(json.RawMessage(raw)); err == nil {
			t.Errorf("%q 应当报错", raw)
		}
	}
}

func TestNewRejectsBadCredential(t *testing.T) {
	t.Parallel()
	raw, _ := json.Marshal(baseConfig())
	if _, err := gcpcloudbuild.New(raw, []byte(`{"type":"service_account"}`)); err == nil {
		t.Fatal("无效的凭据应当报错")
	}
	f := fakecloudbuild.New()
	t.Cleanup(f.Close)
	p, err := gcpcloudbuild.New(raw, f.KeyJSON())
	if err != nil || p == nil {
		t.Fatalf("New = %v, %v", p, err)
	}
	if got := p.Platforms(); !slices.Equal(got, []string{"linux/amd64"}) {
		t.Fatalf("Platforms = %v，期望 [linux/amd64]", got)
	}
	if got := p.Account(); got != fakecloudbuild.Email {
		t.Fatalf("Account = %q，期望 %q", got, fakecloudbuild.Email)
	}
	if got := p.MaxTimeout(); got != gcpcloudbuild.MaxBuildTimeout {
		t.Fatalf("MaxTimeout = %s，期望 %s", got, gcpcloudbuild.MaxBuildTimeout)
	}
}

func TestSubmitTimeoutLimit(t *testing.T) {
	t.Parallel()
	p, f := setup(t, baseConfig())
	okSub := submission("kiln-a1-e1")
	okSub.Timeout = gcpcloudbuild.MaxBuildTimeout
	if _, err := p.Submit(t.Context(), okSub); err != nil {
		t.Fatalf("24h 边界应接受：%v", err)
	}
	badSub := submission("kiln-a2-e1")
	badSub.Timeout = gcpcloudbuild.MaxBuildTimeout + 15*time.Minute
	var rejected *managed.RejectedError
	if _, err := p.Submit(t.Context(), badSub); !errors.As(err, &rejected) {
		t.Fatalf("超出 24h 应返回 RejectedError，实际 = %v", err)
	}
	if n := len(f.Builds()); n != 1 {
		t.Fatalf("超限提交不应发往平台：builds=%d", n)
	}
	// 同时验证进程内替身本身拒绝超过 86400s 的 timeout
	key, err := cloudbuild.ParseKey(f.KeyJSON())
	if err != nil {
		t.Fatal(err)
	}
	client, err := cloudbuild.New(key, cloudbuild.Options{APIBase: f.URL, TokenURL: f.TokenURL, HTTPClient: f.Client()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Create(t.Context(), cloudbuild.Location{Project: fakecloudbuild.Project, Region: region}, &cloudbuild.Build{
		Steps:   []cloudbuild.Step{{Name: image, Args: []string{"attempt"}}},
		Timeout: "87300s",
	})
	if !cloudbuild.IsStatus(err, http.StatusBadRequest) {
		t.Fatalf("替身收到 87300s 超时：err = %v，期望 400", err)
	}
}
