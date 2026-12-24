package workflow

import (
	"maps"
	"regexp"
	"slices"
)

var secretPlaceholder = regexp.MustCompile(`\$\{\{\s*secrets\.([A-Za-z0-9_]+)\s*\}\}`)

// ReferencedSecrets 返回生效定义里仍出现的 secret 名称。
func ReferencedSecrets(s Spec) []string {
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
	return slices.Sorted(maps.Keys(used))
}
