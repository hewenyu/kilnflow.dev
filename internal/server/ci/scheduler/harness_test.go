package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/pgtest"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/engine"
	"github.com/hewenyu/kilnflow.dev/internal/server/notify"
	"github.com/hewenyu/kilnflow.dev/internal/server/outbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

const (
	testLeaseTTL = 2 * time.Minute
	gib          = int64(1 << 30)
)

type harness struct {
	t   *testing.T
	ctx context.Context
	db  *store.DB
	eng *engine.Engine
	ob  *outbox.Writer
	r   *Reserver
	seq atomic.Int64
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{t: t, ctx: t.Context(), db: store.New(pgtest.Pool(t)), ob: outbox.NewWriter(true)}
	h.restart()
	return h
}

func (h *harness) restart() {
	log := slog.New(slog.DiscardHandler)
	h.eng = engine.New(engine.Config{InfraRetryMax: 2, LeaseTTL: testLeaseTTL, CancelGrace: 30 * time.Second, SweepInterval: time.Hour},
		engine.Deps{DB: h.db, CAS: &cas.FSStore{Root: h.t.TempDir()}, Outbox: h.ob, Hub: notify.NewHub(), Log: log})
	h.r = New(Config{LeaseTTL: testLeaseTTL}, Deps{DB: h.db, Engine: h.eng, Outbox: h.ob, Log: log})
}

func (h *harness) next() int64 { return h.seq.Add(1) }

func (h *harness) exec(sql string, args ...any) {
	h.t.Helper()
	if _, err := h.db.Exec(h.ctx, sql, args...); err != nil {
		h.t.Fatalf("%s：%v", sql, err)
	}
}

func (h *harness) queryInt(sql string, args ...any) int64 {
	h.t.Helper()
	var n int64
	if err := h.db.QueryRow(h.ctx, sql, args...).Scan(&n); err != nil {
		h.t.Fatalf("%s：%v", sql, err)
	}
	return n
}

type nativeOpts struct {
	pool      string
	platforms []string
	executors []string
	cap       *store.RunnerCapacity
	ephemeral bool
	spot      bool
}

func (h *harness) addNative(opts ...func(*nativeOpts)) *NativeTrigger {
	h.t.Helper()
	o := nativeOpts{
		pool: "default", platforms: []string{"linux/arm64"}, executors: []string{"oci"},
		cap: &store.RunnerCapacity{Machine: store.Resources{CPU: 8, Memory: 32 * gib}, MaxJobs: 1},
	}
	for _, f := range opts {
		f(&o)
	}
	name := fmt.Sprintf("native-%d", h.next())
	var id int64
	if err := h.db.QueryRow(h.ctx, `INSERT INTO runners (name, public_key, last_seen_at) VALUES ($1, '\x00', now()) RETURNING id`, name).Scan(&id); err != nil {
		h.t.Fatal(err)
	}
	h.exec(`INSERT INTO ci_runners (runner_id, pool, platforms, executors, capacity, ephemeral, spot) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		id, o.pool, o.platforms, o.executors, store.MustJSON(o.cap), o.ephemeral, o.spot)
	return &NativeTrigger{
		Runner:    NativeRunner{ID: id, Name: name, Pool: o.pool, Ephemeral: o.ephemeral, Spot: o.spot, Platforms: o.platforms, Executors: o.executors},
		Report:    &NativeReport{Platforms: o.platforms, Executors: o.executors, Cap: o.cap},
		RequestID: fmt.Sprintf("req-%d", h.next()),
		MaxJobs:   o.cap.MaxJobs,
	}
}

func (h *harness) addRepo(maxConcurrency int) int64 {
	h.t.Helper()
	id := 1000 + h.next()
	h.exec(`INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url, max_concurrency) VALUES ($1, 1, 1, 'o', $2, 'x', $3)`,
		id, fmt.Sprintf("r%d", id), maxConcurrency)
	return id
}

func (h *harness) addRun(repoID int64) int64 {
	h.t.Helper()
	var id int64
	if err := h.db.QueryRow(h.ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'abc', 'webhook', $2, 'active') RETURNING id`, repoID, fmt.Sprintf("run-%d", h.next())).Scan(&id); err != nil {
		h.t.Fatal(err)
	}
	h.exec(`INSERT INTO run_reruns (run_id, rerun, state) VALUES ($1, 0, 'active')`, id)
	return id
}

type jobRow struct {
	name      string
	matrix    map[string]any
	spec      workflow.Spec
	effects   bool
	actionKey string
	state     store.JobState
	fresh     bool
	priority  int
	submitted *time.Time
	needs     []int64
	rerun     int
}

func (h *harness) addJob(runID int64, opts ...func(*jobRow)) int64 {
	h.t.Helper()
	n := h.next()
	j := jobRow{
		name: fmt.Sprintf("job%d", n), state: store.JobPending, priority: 1,
		spec: workflow.Spec{
			Platform: "linux/arm64", Executor: workflow.ExecutorOCI, Container: "alpine", CPU: 1, MemoryBytes: gib,
			Steps: []workflow.StepSpec{{Name: "build", Run: "make", Shell: "sh"}}, TimeoutMinutes: 10,
		},
	}
	for _, f := range opts {
		f(&j)
	}
	var matrix []byte
	if j.matrix != nil {
		matrix = store.MustJSON(j.matrix)
	}
	j.spec.Effects = j.effects
	queuedAgo := 20 * time.Second
	if j.fresh {
		queuedAgo = 0
	}
	var id int64
	if j.needs == nil {
		j.needs = []int64{}
	}
	err := h.db.QueryRow(h.ctx, `INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, matrix, spec, platform, executor_kind, state,
		priority, effects, action_key, input_digest, queued_at, created_at, needs, rerun)
		VALUES ('normal', $1, $2, $3, $2, $4, $5, $6, $7, $8, $9, $10, nullif($11, ''), 'in',
		CASE WHEN $8 <> 'waiting' THEN now() - make_interval(secs => $12) END, coalesce($13, now()), $14, $15) RETURNING id`,
		runID, fmt.Sprintf("%s-%d", j.name, n), j.name, matrix, store.MustJSON(j.spec), j.spec.Platform, j.spec.Executor, j.state,
		j.priority, j.effects, j.actionKey, queuedAgo.Seconds(), j.submitted, j.needs, j.rerun).Scan(&id)
	if err != nil {
		h.t.Fatal(err)
	}
	return id
}

func (h *harness) pendingJob(opts ...func(*jobRow)) int64 {
	h.t.Helper()
	return h.addJob(h.addRun(h.addRepo(8)), opts...)
}

func fresh(j *jobRow) { j.fresh = true }

func submittedAt(at time.Time) func(*jobRow) { return func(j *jobRow) { j.submitted = &at } }

func noPrepare(context.Context, store.Querier, *cistore.Job, int64, int64) (struct{}, error) {
	return struct{}{}, nil
}

func (h *harness) acquireNative(t *NativeTrigger, maxJobs int) Result[struct{}] {
	h.t.Helper()
	tr := *t
	tr.MaxJobs, tr.RequestID = maxJobs, fmt.Sprintf("req-%d", h.next())
	res, err := Reserve(h.ctx, h.r, &tr, nil, noPrepare)
	if err != nil {
		h.t.Fatalf("Native 领取：%v", err)
	}
	return res
}

type jobState struct {
	State      store.JobState
	Epoch      int64
	Attempts   int
	StartedAt  *time.Time
	Lease      *time.Time
	QueuedAt   *time.Time
	Reason     string
	SkipReason string
	Follows    *int64
	Runner     *int64
}

func (h *harness) job(id int64) jobState {
	h.t.Helper()
	var s jobState
	err := h.db.QueryRow(h.ctx, `SELECT j.state, j.epoch, (SELECT count(*) FROM attempts WHERE job_id=j.id), j.started_at, j.lease_expires_at, j.queued_at,
		coalesce(j.reason, ''), coalesce(j.last_skip_reason, ''), j.follows_job_id, a.runner_id
		FROM jobs j LEFT JOIN attempts a ON a.id=j.current_attempt_id WHERE j.id=$1`, id).
		Scan(&s.State, &s.Epoch, &s.Attempts, &s.StartedAt, &s.Lease, &s.QueuedAt, &s.Reason, &s.SkipReason, &s.Follows, &s.Runner)
	if err != nil {
		h.t.Fatalf("读取 job %d：%v", id, err)
	}
	return s
}

func claimedIDs[T any](res Result[T]) []int64 {
	out := make([]int64, 0, len(res.Claims))
	for _, c := range res.Claims {
		out = append(out, c.Job.ID)
	}
	return out
}
