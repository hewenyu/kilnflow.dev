package ai

import (
	"context"
	"strings"

	"github.com/hewenyu/kilnflow.dev/internal/agentcfg"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

type ciGateResult int

const (
	ciGateReady ciGateResult = iota
	ciGateWaiting
	ciGateFailed
)

func (s *Service) evaluateCIGate(ctx context.Context, q store.Querier, repoID int64, pr int, headSHA, baseRef, mode string, fastChecks []string, ciPlanned bool) (ciGateResult, error) {
	if mode == agentcfg.TriggerParallel || s.ciVerif == nil || pr <= 0 {
		return ciGateReady, nil
	}
	verifs, err := s.ciVerif(ctx, q, repoID, pr, headSHA, baseRef, mode == agentcfg.TriggerAfterFastCI)
	if err != nil {
		return ciGateWaiting, err
	}
	ciVerifs := make([]store.Verification, 0, len(verifs))
	for _, v := range verifs {
		if !v.Builtin {
			ciVerifs = append(ciVerifs, v)
		}
	}
	planned := ciPlanned
	checkPlanned := func() (bool, error) {
		if planned || s.prPlanned == nil {
			return planned, nil
		}
		ok, err := s.prPlanned(ctx, q, repoID, pr, headSHA, baseRef)
		if err != nil {
			return false, err
		}
		planned = ok
		return planned, nil
	}
	if len(ciVerifs) == 0 {
		ok, err := checkPlanned()
		if err != nil || !ok {
			return ciGateWaiting, err
		}
		return ciGateReady, nil
	}
	if mode == agentcfg.TriggerAfterFullCI {
		return evaluateFullCI(ciVerifs), nil
	}
	bySource := make(map[string]store.Verification, len(ciVerifs))
	for _, v := range ciVerifs {
		bySource[v.Source] = v
	}
	waiting := false
	for _, req := range fastChecks {
		res, err := evaluateFastCheck(req, bySource, checkPlanned)
		if err != nil {
			return ciGateWaiting, err
		}
		if res == ciGateFailed {
			return ciGateFailed, nil
		}
		if res == ciGateWaiting {
			waiting = true
		}
	}
	if waiting {
		return ciGateWaiting, nil
	}
	return ciGateReady, nil
}

func evaluateFullCI(verifs []store.Verification) ciGateResult {
	for _, v := range verifs {
		switch store.RunState(v.State) {
		case store.RunSucceeded, store.RunSkipped:
		case store.RunFailed, store.RunCancelled:
			return ciGateFailed
		default:
			return ciGateWaiting
		}
	}
	return ciGateReady
}

func evaluateFastCheck(req string, bySource map[string]store.Verification, checkPlanned func() (bool, error)) (ciGateResult, error) {
	wfName, jobName, isJob := strings.Cut(req, "/")
	v, found := bySource[wfName]
	if !found {
		ok, err := checkPlanned()
		if err != nil {
			return ciGateWaiting, err
		}
		if ok {
			return ciGateFailed, nil
		}
		return ciGateWaiting, nil
	}
	rs := store.RunState(v.State)
	if !isJob {
		return runStateGate(rs), nil
	}
	if rs == store.RunSkipped {
		return ciGateReady, nil
	}
	if rs == store.RunFailed && len(v.Jobs) == 0 {
		return ciGateFailed, nil
	}
	return evaluateFastJob(v.Jobs, jobName, rs), nil
}

func runStateGate(rs store.RunState) ciGateResult {
	switch rs {
	case store.RunSucceeded, store.RunSkipped:
		return ciGateReady
	case store.RunFailed, store.RunCancelled:
		return ciGateFailed
	default:
		return ciGateWaiting
	}
}

func evaluateFastJob(jobs []store.VerificationJob, jobName string, rs store.RunState) ciGateResult {
	matched := 0
	waiting := false
	for _, j := range jobs {
		if j.Name != jobName {
			continue
		}
		matched++
		switch store.JobState(j.State) {
		case store.JobSucceeded:
		case store.JobFailed, store.JobCancelled, store.JobTimedOut, store.JobSkipped:
			return ciGateFailed
		default:
			waiting = true
		}
	}
	if matched == 0 {
		if rs.Terminal() {
			return ciGateFailed
		}
		return ciGateWaiting
	}
	if waiting {
		return ciGateWaiting
	}
	return ciGateReady
}
