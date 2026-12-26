package runnerapi

import (
	"math"
	"time"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/shorten"
)

const maxProgressText = 200

func phaseName(p runnerv1.Phase) string {
	switch p {
	case runnerv1.Phase_PHASE_PREPARE:
		return store.PhasePrepare
	case runnerv1.Phase_PHASE_STEP:
		return store.PhaseStep
	case runnerv1.Phase_PHASE_UPLOAD:
		return store.PhaseUpload
	case runnerv1.Phase_PHASE_CLEANUP:
		return store.PhaseCleanup
	case runnerv1.Phase_PHASE_COMPLETE:
		return store.PhaseComplete
	}
	return ""
}

func progressFromProto(p *runnerv1.Progress, step int32, now time.Time) *store.AttemptProgress {
	at := func(ms int64) int64 {
		ms = min(max(ms, 0), int64(math.MaxInt64/time.Millisecond))
		return now.Add(-time.Duration(ms) * time.Millisecond).Unix()
	}
	nonNeg := func(n int64) int64 { return max(n, 0) }
	out := &store.AttemptProgress{
		Phase:          phaseName(p.Phase),
		Detail:         shorten.Text(p.Detail, maxProgressText),
		Step:           int(max(step, -1)),
		PhaseStartedAt: at(p.PhaseElapsedMs),
		MovedAt:        at(p.IdleMs),
		ReportedAt:     now.Unix(),
		FilesTotal:     int(max(p.FilesTotal, 0)),
		FilesSkipped:   int(max(p.FilesSkipped, 0)),
		BytesTotal:     nonNeg(p.BytesTotal),
		Retries:        int(max(p.Retries, 0)),
		LastError:      shorten.Text(p.LastError, maxProgressText),
	}
	out.FilesDone = min(int(max(p.FilesDone, 0)), out.FilesTotal)
	out.BytesDone = min(nonNeg(p.BytesDone), out.BytesTotal)
	out.BytesSent = min(nonNeg(p.BytesSent), out.BytesTotal-out.BytesDone)
	return out
}
