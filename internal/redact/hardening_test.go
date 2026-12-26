package redact

import (
	"encoding/base64"
	"slices"
	"testing"
)

func TestURLSecretsIncludesBase64BasicPair(t *testing.T) {
	t.Parallel()
	secs := URLSecrets("https://alice:s3cr3tpass@example.com/repo.git")
	std := base64.StdEncoding.EncodeToString([]byte("alice:s3cr3tpass"))
	raw := base64.RawStdEncoding.EncodeToString([]byte("alice:s3cr3tpass"))
	if !slices.Contains(secs, std) || !slices.Contains(secs, raw) {
		t.Fatalf("URLSecrets 应包含 Basic base64 编码形式：%v", secs)
	}
	if got := String("Authorization: Basic "+std, secs...); got != "Authorization: Basic "+Mask {
		t.Fatalf("脱敏失败：%q", got)
	}
}
