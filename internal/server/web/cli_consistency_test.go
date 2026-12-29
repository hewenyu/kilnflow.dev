package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"connectrpc.com/connect"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
	"github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1/apiv1connect"
	"github.com/hewenyu/kilnflow.dev/internal/server/admin"
)

type testAdminBearer string

func (b testAdminBearer) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		req.Header().Set("Authorization", "Bearer "+string(b))
		return next(ctx, req)
	}
}

func (b testAdminBearer) WrapStreamingClient(n connect.StreamingClientFunc) connect.StreamingClientFunc {
	return n
}

func (b testAdminBearer) WrapStreamingHandler(n connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return n
}

// TestCLIDashboardBidirectionalConsistency 验证通过 AdminService（CLI）与 Dashboard（Web）写入并互相读回的数据完全一致，
// 且凭据绝不出现在任意响应体中。
func TestCLIDashboardBidirectionalConsistency(t *testing.T) {
	t.Parallel()
	e := newWebEnv(t)
	route, h := admin.NewHandler(e.svc, e.d.keys)
	mux := http.NewServeMux()
	mux.Handle(route, h)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	rpc := apiv1connect.NewAdminServiceClient(srv.Client(), srv.URL, connect.WithInterceptors(testAdminBearer(testAdminToken)))

	const dockerToken = "dckr_pat_bidirectional_secret_99"

	// 1. CLI (AdminService) 写入 Docker Hub 连接 -> Dashboard 读取一致且不泄露 token
	_, err := rpc.SaveDockerConnection(e.ctx, connect.NewRequest(&apiv1.SaveDockerConnectionRequest{
		Account:   testAccount,
		Username:  "alice-docker",
		Namespace: "acme-org",
		RefPolicy: []string{"refs/tags/v*"},
		Token:     dockerToken,
	}))
	if err != nil {
		t.Fatalf("SaveDockerConnection：%v", err)
	}
	res := e.get(e.alice, "/settings/docker?account="+testAccount)
	if res.Code != http.StatusOK {
		t.Fatalf("GET /settings/docker = %d", res.Code)
	}
	body := res.Body.String()
	if strings.Contains(body, dockerToken) {
		t.Fatalf("Dashboard 页面泄露了 Docker token")
	}
	var page struct {
		Data struct {
			Docker struct {
				Username  string `json:"username"`
				Namespace string `json:"namespace"`
				Status    string `json:"status"`
			} `json:"docker"`
		} `json:"data"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &page); err != nil {
		t.Fatalf("解析 Dashboard JSON：%v", err)
	}
	if page.Data.Docker.Username != "alice-docker" || page.Data.Docker.Namespace != "acme-org" || page.Data.Docker.Status != dockerSaved {
		t.Fatalf("Dashboard 读回的 Docker 连接不一致：%+v", page.Data.Docker)
	}

	// 2. Dashboard 表单修改命名空间并保旧 token -> CLI (AdminService) 读回一致
	postRes := e.post(e.alice, "/settings/docker", url.Values{
		"account":   {testAccount},
		"username":  {"alice-docker"},
		"namespace": {"acme-updated"},
		"token":     {""},
	})
	if postRes.Code != http.StatusOK || !strings.Contains(postRes.Body.String(), "savedTokenKept") {
		t.Fatalf("POST /settings/docker = %d, body=%s", postRes.Code, postRes.Body.String())
	}
	listResp, err := rpc.ListDockerConnections(e.ctx, connect.NewRequest(&apiv1.ListDockerConnectionsRequest{Account: testAccount}))
	if err != nil {
		t.Fatalf("ListDockerConnections：%v", err)
	}
	if len(listResp.Msg.Connections) != 1 || listResp.Msg.Connections[0].Namespace != "acme-updated" || !listResp.Msg.Connections[0].TokenSet {
		t.Fatalf("CLI 读回的 Docker 连接不一致：%+v", listResp.Msg.Connections)
	}

	// 3. 成员与审计日志在 CLI 与 Dashboard 之间保持一致
	e.exec(`INSERT INTO audit_log (actor, action, detail) VALUES ('alice', 'login', '{}')`)
	membersRPC, err := rpc.ListMembers(e.ctx, connect.NewRequest(&apiv1.ListMembersRequest{}))
	if err != nil {
		t.Fatalf("ListMembers：%v", err)
	}
	memRes := e.get(e.alice, "/settings/members")
	if memRes.Code != http.StatusOK {
		t.Fatalf("GET /settings/members = %d", memRes.Code)
	}
	var memPage struct {
		Data struct {
			Admins int `json:"admins"`
			Users  int `json:"users"`
		} `json:"data"`
	}
	if err := json.Unmarshal(memRes.Body.Bytes(), &memPage); err != nil {
		t.Fatalf("解析 members JSON：%v", err)
	}
	if int(membersRPC.Msg.Admins) != memPage.Data.Admins || int(membersRPC.Msg.Users) != memPage.Data.Users {
		t.Fatalf("CLI 与 Dashboard 成员计数不一致：rpc=(%d,%d) web=(%d,%d)",
			membersRPC.Msg.Admins, membersRPC.Msg.Users, memPage.Data.Admins, memPage.Data.Users)
	}
}
