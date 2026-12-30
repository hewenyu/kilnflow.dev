package gcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
)

func TestCreateInstanceAsyncZoneOperationFallback(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)
	var pollsA, pollsB atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
		case "/compute/v1/projects/p/zones/z-a/instances":
			fmt.Fprint(w, `{"name":"op-a","status":"RUNNING","targetLink":"projects/p/zones/z-a/instances/vm-1"}`)
		case "/compute/v1/projects/p/zones/z-a/operations/op-a":
			if pollsA.Add(1) == 1 {
				fmt.Fprint(w, `{"name":"op-a","status":"RUNNING"}`)
				return
			}
			fmt.Fprint(w, `{"name":"op-a","status":"DONE","error":{"errors":[{"code":"ZONE_RESOURCE_POOL_EXHAUSTED","message":"zone a exhausted"}]}}`)
		case "/compute/v1/projects/p/zones/z-b/instances":
			fmt.Fprint(w, `{"name":"op-b","status":"PENDING","targetLink":"projects/p/zones/z-b/instances/vm-1"}`)
		case "/compute/v1/projects/p/zones/z-b/operations/op-b":
			if pollsB.Add(1) == 1 {
				fmt.Fprint(w, `{"name":"op-b","status":"RUNNING"}`)
				return
			}
			fmt.Fprint(w, `{"name":"op-b","status":"DONE","targetLink":"projects/p/zones/z-b/instances/vm-1"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv := NewDriver(
		WithHTTPClient(srv.Client()),
		WithAPIURL(srv.URL),
		WithTokenURL(srv.URL+"/token"),
		WithOpPollInterval(time.Millisecond),
	)
	p, err := drv.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := p.CreateInstance(t.Context(), cloud.CreateSpec{
		Name:           "vm-1",
		TemplateConfig: json.RawMessage(`{"machine_type":"e2-standard-2","image":"img","zones":["z-a","z-b"]}`),
	})
	if err != nil {
		t.Fatalf("异步回退到 z-b 应成功，实际 %v", err)
	}
	if res.Zone != "z-b" || pollsA.Load() < 2 || pollsB.Load() < 2 {
		t.Fatalf("异步轮询与回退结果异常：res=%+v pollsA=%d pollsB=%d", res, pollsA.Load(), pollsB.Load())
	}
}

func TestCreateInstanceAsyncBadJSONAndAuthError(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)
	mode := "bad-json"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
		case "/compute/v1/projects/p/zones/z-a/instances":
			if mode == "bad-json" {
				fmt.Fprint(w, `{not-json`)
				return
			}
			fmt.Fprint(w, `{"name":"op-err","status":"RUNNING"}`)
		case "/compute/v1/projects/p/zones/z-a/operations/op-err":
			fmt.Fprint(w, `{"name":"op-err","status":"DONE","error":{"errors":[{"code":"PERMISSIONS_ERROR","message":"denied"}]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv := NewDriver(
		WithHTTPClient(srv.Client()),
		WithAPIURL(srv.URL),
		WithTokenURL(srv.URL+"/token"),
		WithOpPollInterval(time.Millisecond),
	)
	p, err := drv.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
	if err != nil {
		t.Fatal(err)
	}
	tpl := json.RawMessage(`{"machine_type":"e2-standard-2","image":"img","zones":["z-a","z-b"]}`)
	if _, err := p.CreateInstance(t.Context(), cloud.CreateSpec{Name: "vm-bad", TemplateConfig: tpl}); !cloud.IsKind(err, cloud.ErrTransient) {
		t.Fatalf("损坏 JSON 应返回 ErrTransient，实际 %v", err)
	}
	mode = "op-perm"
	if _, err := p.CreateInstance(t.Context(), cloud.CreateSpec{Name: "vm-perm", TemplateConfig: tpl}); !cloud.IsKind(err, cloud.ErrAuth) {
		t.Fatalf("异步权限错误应返回 ErrAuth 且不继续回退，实际 %v", err)
	}
}

func TestDeleteInstanceAsyncZoneOperationPolling(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)
	var delPolls atomic.Int32
	failOp := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
		case r.URL.Path == "/compute/v1/projects/p/zones/z-a/instances/kiln-del" && r.Method == http.MethodGet:
			fmt.Fprint(w, `{"name":"kiln-del","labels":{"managed-by":"kiln","kiln-cluster":"kiln"}}`)
		case r.URL.Path == "/compute/v1/projects/p/zones/z-a/instances/kiln-del" && r.Method == http.MethodDelete:
			fmt.Fprint(w, `{"name":"op-del","status":"RUNNING"}`)
		case r.URL.Path == "/compute/v1/projects/p/zones/z-a/operations/op-del":
			if delPolls.Add(1) == 1 {
				fmt.Fprint(w, `{"name":"op-del","status":"RUNNING"}`)
				return
			}
			if failOp {
				fmt.Fprint(w, `{"name":"op-del","status":"DONE","error":{"errors":[{"code":"BACKEND_ERROR","message":"delete failed"}]}}`)
				return
			}
			fmt.Fprint(w, `{"name":"op-del","status":"DONE"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv := NewDriver(
		WithHTTPClient(srv.Client()),
		WithAPIURL(srv.URL),
		WithTokenURL(srv.URL+"/token"),
		WithOpPollInterval(time.Millisecond),
	)
	p, err := drv.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
	if err != nil {
		t.Fatal(err)
	}
	failOp = true
	if err := p.DeleteInstance(t.Context(), cloud.DeleteSpec{Name: "kiln-del", Zone: "z-a"}); !cloud.IsKind(err, cloud.ErrTransient) {
		t.Fatalf("delete 异步操作失败应返回错误，实际 %v", err)
	}
	failOp = false
	delPolls.Store(0)
	if err := p.DeleteInstance(t.Context(), cloud.DeleteSpec{Name: "kiln-del", Zone: "z-a"}); err != nil {
		t.Fatalf("delete 异步操作成功应返回 nil，实际 %v", err)
	}
	if delPolls.Load() < 2 {
		t.Fatalf("delete 应轮询至 DONE，实际轮询 %d 次", delPolls.Load())
	}
}

func TestZoneOperation404SafetyForCreateAndDelete(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)
	var getCalls atomic.Int32
	var disappearAfter atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
		case r.URL.Path == "/compute/v1/projects/p/zones/z-a/instances" && r.Method == http.MethodPost:
			fmt.Fprint(w, `{"name":"op-create-404","status":"RUNNING"}`)
		case r.URL.Path == "/compute/v1/projects/p/zones/z-a/instances/kiln-del" && r.Method == http.MethodGet:
			n := getCalls.Add(1)
			limit := disappearAfter.Load()
			if limit > 0 && n >= limit {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `{"error":{"code":404,"message":"instance gone"}}`)
				return
			}
			fmt.Fprint(w, `{"name":"kiln-del","labels":{"managed-by":"kiln","kiln-cluster":"kiln"}}`)
		case r.URL.Path == "/compute/v1/projects/p/zones/z-a/instances/kiln-del" && r.Method == http.MethodDelete:
			fmt.Fprint(w, `{"name":"op-del-404","status":"RUNNING"}`)
		case strings.Contains(r.URL.Path, "/operations/"):
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":{"code":404,"message":"operation not found"}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv := NewDriver(
		WithHTTPClient(srv.Client()),
		WithAPIURL(srv.URL),
		WithTokenURL(srv.URL+"/token"),
		WithOpPollInterval(time.Millisecond),
		WithOpWaitTimeout(15*time.Millisecond),
	)
	p, err := drv.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
	if err != nil {
		t.Fatal(err)
	}

	_, err = p.CreateInstance(t.Context(), cloud.CreateSpec{
		Name:           "vm-op-404",
		TemplateConfig: json.RawMessage(`{"machine_type":"e2-standard-2","image":"img","zones":["z-a"]}`),
	})
	if !cloud.IsKind(err, cloud.ErrTransient) || cloud.IsKind(err, cloud.ErrNotFound) {
		t.Fatalf("CreateInstance 轮询操作 404 应返回 ErrTransient 而非 ErrNotFound，实际 %v", err)
	}

	getCalls.Store(0)
	disappearAfter.Store(0)
	err = p.DeleteInstance(t.Context(), cloud.DeleteSpec{Name: "kiln-del", Zone: "z-a"})
	if !cloud.IsKind(err, cloud.ErrTransient) || cloud.IsKind(err, cloud.ErrNotFound) {
		t.Fatalf("DeleteInstance 操作 404 且 VM 仍在时应超时返 ErrTransient，实际 %v", err)
	}
	if getCalls.Load() < 2 {
		t.Fatalf("DeleteInstance 操作 404 后必须回退轮询实例状态，实际 GET 次数 %d", getCalls.Load())
	}

	getCalls.Store(0)
	disappearAfter.Store(3)
	if err := p.DeleteInstance(t.Context(), cloud.DeleteSpec{Name: "kiln-del", Zone: "z-a"}); err != nil {
		t.Fatalf("DeleteInstance 操作 404 后实例确认消失应返回 nil，实际 %v", err)
	}
	if getCalls.Load() != 3 {
		t.Fatalf("期望 GET 3 次（标签核验 + 存活 + 404 确认），实际 %d", getCalls.Load())
	}
}

func TestZoneOperationPollTransientRetryAndEmptyStatus(t *testing.T) {
	t.Parallel()

	d := time.Second
	maxDelay := 5 * time.Second
	wantDelays := []time.Duration{2 * time.Second, 4 * time.Second, 5 * time.Second, 5 * time.Second}
	for _, want := range wantDelays {
		d = nextPollDelay(d, maxDelay)
		if d != want {
			t.Fatalf("nextPollDelay 退避序列偏差：got %v want %v", d, want)
		}
	}

	_, pemStr := testRSAKey(t)
	var polls atomic.Int32
	var emptyMode atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
		case "/compute/v1/projects/p/zones/z-a/instances":
			fmt.Fprint(w, `{"name":"op-retry","status":"RUNNING"}`)
		case "/compute/v1/projects/p/zones/z-a/operations/op-retry":
			if emptyMode.Load() {
				fmt.Fprint(w, `{}`)
				return
			}
			switch polls.Add(1) {
			case 1:
				w.WriteHeader(http.StatusServiceUnavailable)
				fmt.Fprint(w, `{"error":{"code":503,"message":"backend busy"}}`)
			case 2:
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprint(w, `{"error":{"code":429,"message":"rate limited"}}`)
			case 3:
				fmt.Fprint(w, `{"name":"op-retry","status":"RUNNING"}`)
			default:
				fmt.Fprint(w, `{"name":"op-retry","status":"DONE","targetLink":"projects/p/zones/z-a/instances/vm-ok"}`)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv := NewDriver(
		WithHTTPClient(srv.Client()),
		WithAPIURL(srv.URL),
		WithTokenURL(srv.URL+"/token"),
		WithOpPollInterval(time.Millisecond),
		WithOpWaitTimeout(time.Second),
	)
	p, err := drv.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
	if err != nil {
		t.Fatal(err)
	}

	tpl := json.RawMessage(`{"machine_type":"e2-standard-2","image":"img","zones":["z-a"]}`)
	res, err := p.CreateInstance(t.Context(), cloud.CreateSpec{Name: "vm-ok", TemplateConfig: tpl})
	if err != nil {
		t.Fatalf("503/429 瞬态抖动应重试恢复成功，实际 %v", err)
	}
	if res.Zone != "z-a" || polls.Load() != 4 {
		t.Fatalf("重试恢复结果异常：res=%+v polls=%d", res, polls.Load())
	}

	emptyMode.Store(true)
	_, err = p.CreateInstance(t.Context(), cloud.CreateSpec{Name: "vm-empty", TemplateConfig: tpl})
	if !cloud.IsKind(err, cloud.ErrTransient) {
		t.Fatalf("轮询响应缺少 status 字段应返 ErrTransient 而非静默当 DONE，实际 %v", err)
	}
}

func TestZoneOperationWaitTimeoutAndCancel(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)
	var cancelCh chan struct{}
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
		case "/compute/v1/projects/p/zones/z-a/instances":
			fmt.Fprint(w, `{"name":"op-slow","status":"RUNNING"}`)
		case "/compute/v1/projects/p/zones/z-a/operations/op-slow":
			mu.Lock()
			ch := cancelCh
			cancelCh = nil
			mu.Unlock()
			if ch != nil {
				close(ch)
			}
			fmt.Fprint(w, `{"name":"op-slow","status":"RUNNING"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv := NewDriver(
		WithHTTPClient(srv.Client()),
		WithAPIURL(srv.URL),
		WithTokenURL(srv.URL+"/token"),
		WithOpPollInterval(time.Millisecond),
		WithOpWaitTimeout(15*time.Millisecond),
	)
	p, err := drv.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
	if err != nil {
		t.Fatal(err)
	}
	tpl := json.RawMessage(`{"machine_type":"e2-standard-2","image":"img","zones":["z-a"]}`)

	_, err = p.CreateInstance(t.Context(), cloud.CreateSpec{Name: "vm-timeout", TemplateConfig: tpl})
	if !cloud.IsKind(err, cloud.ErrTransient) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("轮询超时应返回包装 DeadlineExceeded 的 ErrTransient，实际 %v", err)
	}

	drvLong := NewDriver(
		WithHTTPClient(srv.Client()),
		WithAPIURL(srv.URL),
		WithTokenURL(srv.URL+"/token"),
		WithOpPollInterval(5*time.Millisecond),
		WithOpWaitTimeout(5*time.Second),
	)
	pLong, err := drvLong.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
	if err != nil {
		t.Fatal(err)
	}

	polled := make(chan struct{})
	mu.Lock()
	cancelCh = polled
	mu.Unlock()

	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-polled
		cancel()
	}()
	_, err = pLong.CreateInstance(ctx, cloud.CreateSpec{Name: "vm-cancel", TemplateConfig: tpl})
	if !cloud.IsKind(err, cloud.ErrTransient) || !errors.Is(err, context.Canceled) {
		t.Fatalf("轮询被取消应返回包装 Canceled 的 ErrTransient，实际 %v", err)
	}
}
