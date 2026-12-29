package main

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
)

func sha256Digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func TestJobDownloadVerificationAndAtomicWrite(t *testing.T) {
	const goodBody = "verified-artifact-bytes-123456"
	goodDigest := sha256Digest([]byte(goodBody))

	var serveBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(serveBody))
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	outPath := filepath.Join(dir, "artifact.bin")
	const orig = "original-file-content"
	if err := os.WriteFile(outPath, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. 截断响应（大小不符）：失败、保留原文件、清理临时文件
	serveBody = goodBody[:10]
	cfg, f, _ := loggedIn(t)
	f.reply("GetJobOutputDownloadURL", &apiv1.GetJobOutputDownloadURLResponse{
		Url: srv.URL + "/blob", Digest: goodDigest, Filename: "artifact.bin", SizeBytes: int64(len(goodBody)),
	})
	got := runApp(t, cfg, "", "job", "download", "11", "--output", "dist", "--path", "artifact.bin", "-o", outPath)
	if got.code != exitError || !strings.Contains(got.stderr, "大小不符") {
		t.Fatalf("截断下载应失败：code=%d stderr=%q", got.code, got.stderr)
	}
	if data, err := os.ReadFile(outPath); err != nil || string(data) != orig {
		t.Fatalf("截断下载后原文件被破坏：%q (%v)", data, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("失败后应清理临时文件，实际 %v (%v)", entries, err)
	}

	// 2. 同长度但摘要不符：失败、保留原文件、清理临时文件
	serveBody = strings.Repeat("X", len(goodBody))
	cfg, f, _ = loggedIn(t)
	f.reply("GetJobOutputDownloadURL", &apiv1.GetJobOutputDownloadURLResponse{
		Url: srv.URL + "/blob", Digest: goodDigest, Filename: "artifact.bin", SizeBytes: int64(len(goodBody)),
	})
	got = runApp(t, cfg, "", "job", "download", "11", "--output", "dist", "--path", "artifact.bin", "-o", outPath)
	if got.code != exitError || !strings.Contains(got.stderr, "摘要不符") {
		t.Fatalf("摘要不符应失败：code=%d stderr=%q", got.code, got.stderr)
	}
	if data, err := os.ReadFile(outPath); err != nil || string(data) != orig {
		t.Fatalf("摘要不符后原文件被破坏：%q (%v)", data, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("失败后应清理临时文件，实际 %v (%v)", entries, err)
	}

	// 3. 校验通过：原子替换目标文件
	serveBody = goodBody
	cfg, f, _ = loggedIn(t)
	f.reply("GetJobOutputDownloadURL", &apiv1.GetJobOutputDownloadURLResponse{
		Url: srv.URL + "/blob", Digest: goodDigest, Filename: "artifact.bin", SizeBytes: int64(len(goodBody)),
	})
	got = runApp(t, cfg, "", "job", "download", "11", "--output", "dist", "--path", "artifact.bin", "-o", outPath)
	if got.code != exitOK {
		t.Fatalf("合法下载失败：code=%d stderr=%q", got.code, got.stderr)
	}
	if data, err := os.ReadFile(outPath); err != nil || string(data) != goodBody {
		t.Fatalf("写入内容不符：%q (%v)", data, err)
	}
}
