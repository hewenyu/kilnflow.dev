package runner

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
)

func TestPreemptWatcherPollsUntilTrue(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	var badHeader atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			badHeader.Store(true)
			http.Error(w, "missing header", http.StatusForbidden)
			return
		}
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusInternalServerError)
		case 2:
			_, _ = w.Write([]byte("FALSE\n"))
		default:
			_, _ = w.Write([]byte("  true \n"))
		}
	}))
	t.Cleanup(srv.Close)

	w := newGCPPreemptWatcher(srv.URL, 10*time.Millisecond, slog.New(slog.DiscardHandler))
	if !w.watch(t.Context()) {
		t.Fatal("watch 返回 false，期望 true")
	}
	if badHeader.Load() {
		t.Error("未携带 Metadata-Flavor: Google 请求头")
	}
	if calls.Load() < 3 {
		t.Errorf("请求次数 = %d，期望至少 3 次", calls.Load())
	}
}

func TestPreemptWatcherStopsOnCancel(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("FALSE"))
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	w := newGCPPreemptWatcher(srv.URL, 10*time.Millisecond, slog.New(slog.DiscardHandler))
	if w.watch(ctx) {
		t.Fatal("ctx 取消时 watch 应返回 false")
	}
}

func TestEphemeralGCPPreemptionAbortsJobAsInfraPreempted(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	r.preemptRetryInterval = 10 * time.Millisecond

	preemptNow := make(chan struct{})
	var headerOK atomic.Bool
	metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Metadata-Flavor") == "Google" {
			headerOK.Store(true)
		}
		select {
		case <-preemptNow:
			_, _ = w.Write([]byte("TRUE"))
		case <-req.Context().Done():
		}
	}))
	t.Cleanup(metaSrv.Close)

	var poweredOff atomic.Int32
	r.SetEphemeral(EphemeralOptions{
		Enabled:          true,
		FirstIdleTimeout: 30 * time.Second,
		IdleTimeout:      30 * time.Second,
		MaxLifetime:      30 * time.Second,
		CloudMetadata:    "gcp",
		PreemptURL:       metaSrv.URL,
		PoweroffOnExit:   true,
		PoweroffFn: func() error {
			poweredOff.Add(1)
			return nil
		},
	})

	started := filepath.Join(t.TempDir(), "started")
	spec := hostJob(1, bash("long", `printf ok > "$STARTED"; sleep 30`))
	spec.Env = map[string]string{"STARTED": started}
	fs.addJob(spec)

	_, errc := startRun(t, r)
	deadline := time.Now().Add(waitTimeout)
	for !exists(started) {
		if time.Now().After(deadline) {
			t.Fatal("等待 job 1 启动超时")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := len(fs.acquireRequests()); n != 1 {
		t.Fatalf("任务执行期间不应发起并发 Acquire，实际收到 %d 次", n)
	}
	close(preemptNow)

	if err := recv(t, errc, "Run 返回"); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if !headerOK.Load() {
		t.Error("未携带 Metadata-Flavor: Google 请求头")
	}

	got := recv(t, fs.completed, "被抢占 job 的 Complete")
	if got.Outcome != runnerv1.Outcome_OUTCOME_INFRA_ERROR {
		t.Fatalf("Outcome = %v，期望 OUTCOME_INFRA_ERROR（不能是 OUTCOME_CANCELLED）", got.Outcome)
	}
	if got.ErrorClass != "infra.preempted" {
		t.Errorf("ErrorClass = %q，期望 infra.preempted", got.ErrorClass)
	}
	if got.Message != "实例收到云厂商 Spot 抢占通知" {
		t.Errorf("Message = %q，期望 %q", got.Message, "实例收到云厂商 Spot 抢占通知")
	}
	if reasons := fs.retireReasons(); !slices.Equal(reasons, []string{"preempted"}) {
		t.Errorf("retire reasons = %v，期望 [preempted]", reasons)
	}
	if poweredOff.Load() != 1 {
		t.Errorf("PoweroffFn 调用 %d 次，期望 1 次", poweredOff.Load())
	}
}
