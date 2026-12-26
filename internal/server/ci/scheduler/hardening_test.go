package scheduler

import (
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func TestSelectorDoesNotClobberSkipWithIncompatibleResource(t *testing.T) {
	t.Parallel()
	snap := &Snapshot{
		Natives: map[int64]*NativeRunner{
			1: {ID: 1, Name: "linux-box", Pool: "default", Online: true, Platforms: []string{"linux/amd64"}, Executors: []string{"oci"}},
			2: {ID: 2, Name: "mac-box", Pool: "default", Online: true, Platforms: []string{"darwin/arm64"}, Executors: []string{"host"}},
		},
	}
	j := &cistore.Job{ID: 99, Platform: "darwin/arm64", Executor: workflow.ExecutorHost}

	sel := NewSelector(snap, Resource{Native: snap.Natives[1]}, time.Now(), 1, 0, nil)
	if _, err := sel.Consider(j); err != nil {
		t.Fatal(err)
	}
	if got := sel.Skip[j.ID]; got != "" {
		t.Fatalf("存在兼容资源时不应用不兼容 Runner 的原因覆盖 last_skip_reason，实际 %q", got)
	}

	onlyIncompatible := &Snapshot{Natives: map[int64]*NativeRunner{1: snap.Natives[1]}}
	sel2 := NewSelector(onlyIncompatible, Resource{Native: snap.Natives[1]}, time.Now(), 1, 0, nil)
	if _, err := sel2.Consider(j); err != nil {
		t.Fatal(err)
	}
	if got := sel2.Skip[j.ID]; got == "" {
		t.Fatal("没有任何兼容资源时应记录不兼容原因")
	}
}
