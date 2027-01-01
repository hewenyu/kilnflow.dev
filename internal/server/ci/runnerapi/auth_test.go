package runnerapi

import (
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"testing"
	"time"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
)

func TestEnrollTokenShapeFastReject(t *testing.T) {
	t.Parallel()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{}
	badTokens := []struct {
		name  string
		token string
	}{
		{"空令牌", ""},
		{"缺少前缀", "bad-token-1234567890"},
		{"仅有前缀", "kiln-enroll-"},
		{"过短", "kiln-enroll-abc"},
		{"过长", "kiln-enroll-" + strings.Repeat("a", maxEnrollTokenLen)},
		{"含非法字符", "kiln-enroll-bad token!"},
	}
	for _, tc := range badTokens {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.enrollCI(t.Context(), &runnerv1.EnrollRequest{
				Token:     tc.token,
				Name:      "r1",
				PublicKey: pub,
			})
			if !IsRejection(err) || !strings.Contains(err.Error(), "无效、已使用或已过期") {
				t.Fatalf("token=%q 应在进 DB 前快拒，实际 err=%v", tc.token, err)
			}
		})
	}
}

func TestAuthenticateInputFastReject(t *testing.T) {
	t.Parallel()
	svc := &Service{}
	now := time.Now().Unix()
	validSig := make([]byte, ed25519.SignatureSize)
	validNonce := "0123456789abcdef"

	cases := []struct {
		name     string
		runnerID int64
		ts       int64
		nonce    string
		sig      []byte
		wantErr  string
	}{
		{"无效 RunnerID", 0, now, validNonce, validSig, "Runner ID 无效"},
		{"负数 RunnerID", -1, now, validNonce, validSig, "Runner ID 无效"},
		{"签名长度不对", 1, now, validNonce, []byte("short"), "签名无效"},
		{"时间偏差超限", 1, now - 300, validNonce, validSig, "时间戳"},
		{"随机数过短", 1, now, "short", validSig, "随机数无效"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := svc.authenticateRunner(t.Context(), tc.runnerID, tc.ts, tc.nonce, tc.sig)
			if !IsRejection(err) || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("%s 应在进 DB 前快拒包含 %q，实际 err=%v", tc.name, tc.wantErr, err)
			}
		})
	}
}
