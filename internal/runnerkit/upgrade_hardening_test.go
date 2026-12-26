package runnerkit

import (
	"log/slog"
	"net/http"
	"net/url"
	"testing"
)

func TestUpgradeClientRejectsHTTPSDowngrade(t *testing.T) {
	t.Parallel()
	u := newUpgraderVersion(&Home{Dir: t.TempDir(), Prog: &Program{Name: "kiln-runner"}}, true, slog.New(slog.DiscardHandler), "1.0.0", false, nil)
	httpsURL, _ := url.Parse("https://registry.npmjs.org/pkg.tgz")
	httpURL, _ := url.Parse("http://evil.example/pkg.tgz")
	err := u.client.CheckRedirect(&http.Request{URL: httpURL}, []*http.Request{{URL: httpsURL}})
	if err == nil {
		t.Fatal("应拒绝 HTTPS 到 HTTP 的降级重定向")
	}
}
