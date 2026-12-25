package workflow

import (
	"errors"
	"maps"
	"slices"

	"github.com/hewenyu/kilnflow.dev/internal/expr"
)

type VarUsage struct {
	Names          map[string]struct{}
	All            bool
	ChoosesSecrets map[string]struct{}
	ChoosesAll     bool
}

func (u VarUsage) Empty() bool {
	return !u.All && len(u.Names) == 0
}

func (u VarUsage) Uses(name string) bool {
	if u.All {
		return true
	}
	_, ok := u.Names[name]
	return ok
}

func (u VarUsage) Chooses(name string) bool {
	if u.ChoosesAll {
		return true
	}
	_, ok := u.ChoosesSecrets[name]
	return ok
}

type varTracker struct {
	usage     VarUsage
	inControl bool
	muted     bool
	fieldVars map[string]struct{}
	fieldAll  bool
}

func newVarTracker() *varTracker {
	return &varTracker{
		usage: VarUsage{
			Names:          map[string]struct{}{},
			ChoosesSecrets: map[string]struct{}{},
		},
	}
}

func (t *varTracker) read(name string) {
	if t.muted {
		return
	}
	t.usage.Names[name] = struct{}{}
	if t.inControl {
		t.usage.ChoosesSecrets[name] = struct{}{}
	}
	if t.fieldVars != nil {
		t.fieldVars[name] = struct{}{}
	}
}

func (t *varTracker) readAll() {
	if t.muted {
		return
	}
	t.usage.All = true
	if t.inControl {
		t.usage.ChoosesAll = true
	}
	if t.fieldVars != nil {
		t.fieldAll = true
	}
}

func (t *varTracker) failAll() {
	if t == nil {
		return
	}
	t.usage.All = true
	t.usage.ChoosesAll = true
}

func (t *varTracker) control(fn func()) {
	if t == nil {
		fn()
		return
	}
	prev := t.inControl
	t.inControl = true
	defer func() { t.inControl = prev }()
	fn()
}

func (t *varTracker) mute(fn func()) {
	if t == nil {
		fn()
		return
	}
	prev := t.muted
	t.muted = true
	defer func() { t.muted = prev }()
	fn()
}

func (t *varTracker) secretField(fn func() (string, []string)) (string, []string) {
	if t == nil || t.muted {
		return fn()
	}
	prevVars, prevAll := t.fieldVars, t.fieldAll
	local := map[string]struct{}{}
	t.fieldVars, t.fieldAll = local, false
	out, names := fn()
	localAll := t.fieldAll
	t.fieldVars, t.fieldAll = prevVars, prevAll
	if prevVars != nil {
		for name := range local {
			prevVars[name] = struct{}{}
		}
		if localAll {
			t.fieldAll = true
		}
	}
	if len(names) > 0 || secretPlaceholder.FindStringIndex(out) != nil {
		if localAll {
			t.usage.ChoosesAll = true
		}
		for name := range local {
			t.usage.ChoosesSecrets[name] = struct{}{}
		}
	}
	return out, names
}

type trackedVars struct {
	values  expr.Lenient
	tracker *varTracker
}

func (v *trackedVars) Get(key string) (any, error) {
	v.tracker.read(key)
	return v.values.Get(key)
}

func (v *trackedVars) JSON() any {
	v.tracker.readAll()
	return v.values.JSON()
}

func ExpandJobVariant(w *Workflow, pc PlanContext, jobID, jobKey string) (*Plan, *PlannedJob, VarUsage) {
	x := newExpander(w, pc)
	x.vars = newVarTracker()
	j := w.Job(jobID)
	if j == nil {
		x.errf(Pos{}, "没有 job %s", jobID)
		x.vars.failAll()
		return x.p, nil, x.vars.usage
	}
	var combos []map[string]any
	var order []string
	var err error
	x.vars.control(func() {
		combos, order, err = expandMatrix(j, x.baseCtx(staticEnvironment(j)))
	})
	if err != nil {
		x.errf(j.Pos, "job %s 的矩阵：%v", j.ID, err)
		x.vars.failAll()
		return x.p, nil, x.vars.usage
	}
	if len(combos) == 0 {
		x.errf(j.Pos, "job %s 的矩阵展开后为空", j.ID)
		x.vars.failAll()
		return x.p, nil, x.vars.usage
	}
	if len(combos) > MaxJobs {
		x.errf(Pos{}, "矩阵展开后共有 %d 个 job，超过上限 %d", len(combos), MaxJobs)
		x.vars.failAll()
		return x.p, nil, x.vars.usage
	}
	seenKeys := map[string]bool{}
	var target map[string]any
	for _, combo := range combos {
		key := JobKey(j.ID, combo)
		if seenKeys[key] {
			x.errf(j.Pos, "job %s 的矩阵中有重复的变体", key)
			x.vars.failAll()
			return x.p, nil, x.vars.usage
		}
		seenKeys[key] = true
		if key == jobKey {
			target = combo
		}
	}
	if target == nil {
		return x.p, nil, x.vars.usage
	}
	pj, err := x.expandJob(j, target, order)
	if err != nil {
		x.errs(j.Pos, "job "+j.ID+"：", err)
		x.vars.failAll()
		return x.p, nil, x.vars.usage
	}
	x.p.Jobs = append(x.p.Jobs, pj)
	return x.p, pj, x.vars.usage
}

var errVarsUnavailable = errors.New("vars 在此处不可用")

type denyVars struct {
	touched bool
}

func (d *denyVars) Get(string) (any, error) {
	d.touched = true
	return nil, errVarsUnavailable
}

func (d *denyVars) JSON() any {
	d.touched = true
	return map[string]any{}
}

func GuaranteedSecrets(w *Workflow, pc PlanContext, jobID string, savedMatrix map[string]any) []string {
	j := w.Job(jobID)
	if j == nil {
		return nil
	}
	dv := &denyVars{}
	base := expr.Context{
		ctxGitHub: expr.Strict{Name: ctxGitHub, Fields: pc.GitHub},
		ctxInputs: dispatchInputs(w, pc),
		ctxVars:   dv,
		ctxMatrix: matrixCtx(j, savedMatrix),
	}
	run := maps.Clone(base)
	run[ctxKiln] = expr.Strict{Name: ctxKiln, Fields: map[string]any{
		"workspace":   WorkspacePlaceholder,
		"commit_time": float64(pc.CommitTime),
	}}
	out := map[string]struct{}{}
	overridden := map[string]bool{}
	j.Env.Each(func(k, _ string) { overridden[k] = true })
	w.Env.Each(func(k, v string) {
		if !overridden[k] {
			collectGuaranteed(run, dv, v, out)
		}
	})
	j.Env.Each(func(_, v string) { collectGuaranteed(run, dv, v, out) })
	switch {
	case j.Release != nil:
		for _, im := range j.Release.Images {
			collectGuaranteed(run, dv, im.Username, out)
			collectGuaranteed(run, dv, im.Password, out)
		}
		for _, up := range j.Release.Uploads {
			collectGuaranteed(run, dv, up.Token, out)
		}
	case j.Image == nil:
		if s := j.Signing; s != nil {
			for _, p := range s.ProvisioningProfiles {
				collectGuaranteed(run, dv, p, out)
			}
			for _, c := range s.Certificates {
				collectGuaranteed(run, dv, c.P12, out)
				collectGuaranteed(run, dv, c.Password, out)
			}
			if n := s.Notary; n != nil {
				for _, f := range []string{n.Profile, n.AppleID, n.TeamID, n.Password, n.Key, n.KeyID, n.Issuer} {
					collectGuaranteed(run, dv, f, out)
				}
			}
		}
		for _, st := range j.Steps {
			if st.If != "" {
				dv.touched = false
				ok, err := expr.EvalCondition(st.If, base)
				if err != nil || dv.touched || !ok {
					continue
				}
			}
			st.Env.Each(func(_, v string) { collectGuaranteed(run, dv, v, out) })
		}
	}
	return slices.Sorted(maps.Keys(out))
}

func collectGuaranteed(ctx expr.Context, dv *denyVars, field string, out map[string]struct{}) {
	dv.touched = false
	used := &expr.Placeholder{Prefix: ctxSecrets, Used: map[string]bool{}}
	fctx := maps.Clone(ctx)
	fctx[ctxSecrets] = used
	s, err := expr.Interpolate(field, fctx)
	if err != nil || dv.touched {
		return
	}
	present := map[string]struct{}{}
	for _, m := range secretPlaceholder.FindAllStringSubmatch(s, -1) {
		present[m[1]] = struct{}{}
	}
	for _, name := range used.Names() {
		if _, ok := present[name]; ok {
			out[name] = struct{}{}
		}
	}
}
