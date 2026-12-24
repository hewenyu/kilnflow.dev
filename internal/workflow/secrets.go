package workflow

import (
	"maps"
	"regexp"
	"slices"
)

var secretPlaceholder = regexp.MustCompile(`\$\{\{ secrets\.([A-Za-z0-9_]+) \}\}`)

type secretRefs struct {
	env   map[string][]string
	extra []string
}

func (r *secretRefs) setEnv(key string, names []string) {
	if r.env == nil {
		r.env = map[string][]string{}
	}
	r.env[key] = names
}

func (r *secretRefs) add(names []string) {
	r.extra = append(r.extra, names...)
}

func (r *secretRefs) names() []string {
	used := map[string]struct{}{}
	for _, names := range r.env {
		for _, name := range names {
			used[name] = struct{}{}
		}
	}
	for _, name := range r.extra {
		used[name] = struct{}{}
	}
	return slices.Sorted(maps.Keys(used))
}

// ReferencedSecrets 返回 Spec.Secrets 里仍以固定占位符出现在生效定义中的名称。
func ReferencedSecrets(s Spec) []string {
	present := placeholderNames(s)
	seen := map[string]struct{}{}
	var out []string
	for _, name := range s.Secrets {
		if _, ok := present[name]; !ok {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

func placeholderNames(s Spec) map[string]struct{} {
	used := map[string]struct{}{}
	add := func(v string) {
		for _, m := range secretPlaceholder.FindAllStringSubmatch(v, -1) {
			used[m[1]] = struct{}{}
		}
	}
	for _, v := range s.Env {
		add(v)
	}
	for _, st := range s.Steps {
		for _, v := range st.Env {
			add(v)
		}
	}
	if s.Signing != nil {
		for _, c := range s.Signing.Certificates {
			add(c.P12)
			add(c.Password)
		}
		for _, p := range s.Signing.ProvisioningProfiles {
			add(p)
		}
		if n := s.Signing.Notary; n != nil {
			add(n.Profile)
			add(n.AppleID)
			add(n.TeamID)
			add(n.Password)
			add(n.Key)
			add(n.KeyID)
			add(n.Issuer)
		}
	}
	if s.Release != nil {
		for _, im := range s.Release.Images {
			add(im.Username)
			add(im.Password)
		}
		for _, u := range s.Release.Uploads {
			add(u.Token)
		}
	}
	return used
}
