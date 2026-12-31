//go:build unix

package runner

import (
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
)

func TestRunnerStartDedupAndState(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	dir := t.TempDir()
	fifo := filepath.Join(dir, "release")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	count := filepath.Join(dir, "count")
	spec := hostJob(1, bash("wait", `echo run >> "$COUNT"; read -r _ < "$FIFO"`))
	spec.Env = map[string]string{"FIFO": fifo, "COUNT": count}
	spec.Resources = &runnerv1.Resources{Cpu: 2, MemoryBytes: 2 << 30}
	fs.register(spec)

	var wg sync.WaitGroup
	r.start(t.Context(), &wg, spec)
	r.start(t.Context(), &wg, spec)
	r.start(t.Context(), &wg, hostJob(2, bash("extra", `echo extra >> "$COUNT"`)))
	st := r.stateMsg()
	if st.RunningJobs != 1 || len(st.Running) != 1 || st.Running[0].AttemptId != 1 || st.GetCapacity().GetMaxJobs() != 1 {
		t.Errorf("执行中的 job = %d %v max_jobs=%d", st.RunningJobs, st.Running, st.GetCapacity().GetMaxJobs())
	}
	if st.Free.Cpu != 0.001 || st.Free.MemoryBytes != 1 {
		t.Errorf("执行中的空闲资源 = %v，期望 0.001 CPU / 1 B", st.Free)
	}
	if n := r.freeSlots(); n != 0 {
		t.Errorf("freeSlots = %d，期望 0", n)
	}
	if err := os.WriteFile(fifo, []byte("go\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	recv(t, r.done, "job 结束的信号")
	if b, err := os.ReadFile(count); err != nil || string(b) != "run\n" {
		t.Errorf("step 执行次数：%q，%v", b, err)
	}
	st = r.stateMsg()
	if st.RunningJobs != 0 || st.Free.Cpu != 7 || st.Free.MemoryBytes != 15<<30 || r.freeSlots() != 1 {
		t.Errorf("结束后的状态 = %v，freeSlots = %d", st, r.freeSlots())
	}
}
