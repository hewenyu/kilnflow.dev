package repodir

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	gh "github.com/hewenyu/kilnflow.dev/internal/github"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func TestCheckPull(t *testing.T) {
	t.Parallel()
	author := gh.Account{ID: 17, Login: "alice", Type: "User"}
	repo := &store.Repo{ID: 1, Owner: "tester", Name: "priv", Active: true}
	fork := gh.PullRequest{
		Number: 7, State: "open", User: author,
		Head: gh.PRRef{Ref: "topic", SHA: strings.Repeat("a", 40), Repo: gh.Repository{ID: 9, Owner: author}},
		Base: gh.PRRef{Ref: "main", SHA: strings.Repeat("b", 40), Repo: gh.Repository{ID: repo.ID}},
	}
	const write = `{"permission":"write","user":{"id":17,"login":"Alice"}}`
	for _, tc := range []struct {
		name     string
		change   func(*gh.PullRequest)
		response string
		denied   string
	}{
		{"同仓不查权限", func(p *gh.PullRequest) { p.Head.Repo = p.Base.Repo; p.User = gh.Account{} }, "", ""},
		{"同名账号", nil, `{"permission":"write","user":{"id":18,"login":"alice"}}`, "账号"},
		{"未返回账号", nil, `{"permission":"admin","user":null}`, "账号"},
		{"只读自定义角色", nil, `{"permission":"read","role_name":"write","user":{"id":17,"login":"alice"}}`, "写权限"},
		{"未知权限", nil, `{"permission":"custom","user":{"id":17,"login":"alice"}}`, "写权限"},
		{"写权限", nil, write, ""},
		{"他人的 fork", func(p *gh.PullRequest) { p.Head.Repo.Owner.ID++ }, "", "作者本人"},
		{"来源缺失", func(p *gh.PullRequest) { p.Head.Repo = gh.Repository{} }, "", "来源"},
		{"目标错配", func(p *gh.PullRequest) { p.Base.Repo = p.Head.Repo }, "", "目标"},
		{"无作者", func(p *gh.PullRequest) { p.User = gh.Account{} }, "", "作者本人"},
		{"Bot", func(p *gh.PullRequest) { p.User.Type = "Bot" }, "", "作者本人"},
		{"已关闭", func(p *gh.PullRequest) { p.State = "closed" }, "", "未打开"},
		{"head 缺失", func(p *gh.PullRequest) { p.Head.SHA = "" }, "", "head"},
		{"base 缺失", func(p *gh.PullRequest) { p.Base.SHA = "" }, "", "base"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr := fork
			if tc.change != nil {
				tc.change(&pr)
			}
			var inst *gh.Inst
			if tc.response != "" {
				e := newEnv(t)
				inst = e.client.Inst(e.inst)
				e.overrides["GET /repos/tester/priv/collaborators/alice/permission"] = respond(http.StatusOK, tc.response)
			}
			err := CheckPull(t.Context(), inst, repo, &pr)
			if tc.denied == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if reason, ok := errors.AsType[PullDenied](err); !ok || !strings.Contains(string(reason), tc.denied) {
				t.Fatalf("期望拒绝并说明 %q，得到 %v", tc.denied, err)
			}
		})
	}
}
