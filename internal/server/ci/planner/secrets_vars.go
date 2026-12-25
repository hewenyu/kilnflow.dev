package planner

import (
	"cmp"
	"strings"

	"github.com/hewenyu/kilnflow.dev/internal/expr"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func varsUsedByJob(pr *plannedRun, job *cistore.Job, run *cistore.Run) (map[string]struct{}, bool) {
	if pr == nil || pr.Plan == nil || pr.Plan.Workflow == nil || job == nil {
		return nil, true
	}
	w := pr.Plan.Workflow
	j := w.Job(job.JobName)
	if j == nil {
		return nil, true
	}
	c := varCollector{names: map[string]struct{}{}, ctx: repairContext(run, job, j)}
	overridden := map[string]struct{}{}
	j.Env.Each(func(k, _ string) { overridden[k] = struct{}{} })
	w.Env.Each(func(k, v string) {
		if _, ok := overridden[k]; ok {
			return
		}
		c.add(v)
	})
	if w.Concurrency != nil {
		c.add(w.Concurrency.Group)
		c.cond(w.Concurrency.CancelInProgress)
	}
	c.job(w, j)
	if c.all {
		return nil, true
	}
	return c.names, false
}

type varCollector struct {
	names map[string]struct{}
	all   bool
	ctx   expr.Context
}

func repairContext(run *cistore.Run, job *cistore.Job, j *workflow.Job) expr.Context {
	ctx := expr.Context{}
	if run != nil {
		ctx["github"] = run.GitHubCtx.Map()
		if run.Inputs != nil {
			ctx["inputs"] = run.Inputs
		}
	}
	if j != nil && j.Strategy.Matrix != nil && job != nil {
		ctx["matrix"] = expr.Strict{Name: "matrix", Fields: job.Matrix}
	} else {
		ctx["matrix"] = expr.Lenient{}
	}
	return ctx
}

func (c *varCollector) job(w *workflow.Workflow, j *workflow.Job) {
	c.add(j.Name, j.RunsOn, j.Pool, j.Host, j.Container, j.VM, j.Environment, j.EnvironmentURL, j.Resources.Memory)
	c.cond(j.If)
	c.ordered(j.Env)
	if j.Concurrency != nil {
		c.add(j.Concurrency.Group)
		c.cond(j.Concurrency.CancelInProgress)
	}
	c.matrix(j.Strategy.Matrix)
	for _, in := range j.Inputs {
		c.add(in)
	}
	if j.Outputs != nil {
		j.Outputs.Each(func(_, v string) { c.add(v) })
	}
	for _, f := range j.Fetch {
		c.add(f.From, f.To)
		for _, v := range f.Matrix {
			c.add(v)
		}
	}
	for _, rt := range j.Runtimes {
		c.add(rt)
	}
	for _, tc := range j.Toolcache {
		c.add(tc.Name, tc.Env)
	}
	for _, svc := range j.Services {
		c.add(svc.Name, svc.Image)
		c.ordered(svc.Env)
		c.add(svc.Command...)
	}
	c.add(j.Repositories...)
	if j.Release == nil && j.Image == nil {
		shell := cmp.Or(j.Defaults.Shell, w.Defaults.Shell)
		wd := cmp.Or(j.Defaults.WorkingDirectory, w.Defaults.WorkingDirectory)
		for _, st := range j.Steps {
			c.cond(st.If)
			if c.stepNeverRuns(st.If) {
				continue
			}
			c.add(st.ID, st.Name, st.Run, cmp.Or(st.Shell, shell), cmp.Or(st.WorkingDirectory, wd))
			c.ordered(st.Env)
		}
	}
	c.signing(j.Signing)
	c.release(j.Release)
	c.image(j.Image)
}

func (c *varCollector) signing(s *workflow.Signing) {
	if s == nil {
		return
	}
	for _, cert := range s.Certificates {
		c.add(cert.P12, cert.Password)
	}
	c.add(s.ProvisioningProfiles...)
	if s.Notary != nil {
		n := s.Notary
		c.add(n.Profile, n.AppleID, n.TeamID, n.Password, n.Key, n.KeyID, n.Issuer)
	}
}

func (c *varCollector) release(r *workflow.Release) {
	if r == nil {
		return
	}
	c.add(r.Checksums)
	if r.GitHub != nil {
		g := r.GitHub
		c.add(g.Repository, g.Target, g.Checksums, g.Sign, g.Provenance, g.NotesFrom, g.Prerelease, g.Latest)
		c.assets(g.Assets)
	}
	c.assets(r.Assets)
	for _, n := range r.Npm {
		c.add(n.From, n.Name, n.Access, n.DistTag)
		c.add(n.Files...)
		c.any(n.Package)
	}
	for _, img := range r.Images {
		c.add(img.From, img.Name, img.Username, img.Password, img.Sign)
		c.add(img.Tags...)
		c.add(img.FloatingTags...)
	}
	for _, rt := range r.Runtimes {
		c.add(rt.From, rt.Name, rt.Version, rt.Platform)
		c.any(rt.Env)
	}
	for _, up := range r.Uploads {
		c.add(up.Name, up.URL, up.Token, up.Latest, up.Prerelease)
	}
}

func (c *varCollector) assets(assets []workflow.Asset) {
	for _, a := range assets {
		c.add(a.From, a.Archive, a.Name)
	}
}

func (c *varCollector) image(img *workflow.ImageJob) {
	if img == nil {
		return
	}
	c.add(img.Base, img.Workdir, img.User)
	c.add(img.Platforms...)
	c.add(img.Entrypoint...)
	c.add(img.Cmd...)
	c.ordered(img.Env)
	c.ordered(img.Labels)
	for _, f := range img.Files {
		c.add(f.From, f.To)
		for _, v := range f.Select {
			c.add(v)
		}
	}
}

func (c *varCollector) matrix(v any) { c.any(v) }

func (c *varCollector) any(v any) {
	switch x := v.(type) {
	case nil:
	case string:
		c.add(x)
	case map[string]any:
		for _, item := range x {
			c.any(item)
		}
	case []any:
		for _, item := range x {
			c.any(item)
		}
	}
}

func (c *varCollector) ordered(m *workflow.OrderedMap) {
	m.Each(func(_, v string) { c.add(v) })
}

func (c *varCollector) stepNeverRuns(cond string) bool {
	value, known := conditionKnown(cond, c.ctx)
	return known && !value
}

func conditionKnown(cond string, ctx expr.Context) (bool, bool) {
	if ctx == nil {
		return expr.ConstantCondition(cond)
	}
	ok, err := expr.EvalCondition(cond, knownConditionContext(ctx))
	if err != nil {
		return false, false
	}
	return ok, true
}

func knownConditionContext(ctx expr.Context) expr.Context {
	out := expr.Context{}
	for k, v := range ctx {
		if strings.EqualFold(k, "vars") || strings.EqualFold(k, "secrets") {
			continue
		}
		out[k] = v
	}
	return out
}

func (c *varCollector) cond(s string) {
	s = strings.TrimSpace(s)
	if s == "" || c.all {
		return
	}
	if expr.HasExpr(s) {
		c.add(s)
		return
	}
	c.add("${{ " + s + " }}")
}

func varChoosesSecrets(pr *plannedRun, run *cistore.Run, job *cistore.Job, name string) bool {
	if pr == nil || pr.Plan == nil || pr.Plan.Workflow == nil || job == nil {
		return true
	}
	j := pr.Plan.Workflow.Job(job.JobName)
	if j == nil {
		return true
	}
	c := varCollector{names: map[string]struct{}{}, ctx: repairContext(run, job, j)}
	c.cond(j.If)
	if j.Concurrency != nil {
		c.cond(j.Concurrency.CancelInProgress)
	}
	c.matrix(j.Strategy.Matrix)
	for _, st := range j.Steps {
		c.cond(st.If)
	}
	if c.all {
		return true
	}
	_, ok := c.names[name]
	return ok
}

func varsRef(ref string) (name string, vars bool, all bool) {
	head, rest, found := strings.Cut(ref, ".")
	if !strings.EqualFold(head, "vars") {
		return "", false, false
	}
	if !found {
		return "", true, true
	}
	name, _, _ = strings.Cut(rest, ".")
	if name == "" {
		return "", false, false
	}
	return name, true, false
}

func (c *varCollector) add(ss ...string) {
	if c.all {
		return
	}
	for _, s := range ss {
		refs, err := expr.StringRefsLiveContext(s, c.ctx)
		if err != nil {
			c.all = true
			return
		}
		for _, ref := range refs {
			name, vars, all := varsRef(ref)
			if all {
				c.all = true
				return
			}
			if vars {
				c.names[name] = struct{}{}
			}
		}
	}
}
