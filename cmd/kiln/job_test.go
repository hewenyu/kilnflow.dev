package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

func TestJobDetail_attemptProfile(t *testing.T) {
	cfg, f, _ := loggedIn(t)
	exit137 := int32(137)
	jobResp := &apiv1.GetJobResponse{
		Job: &apiv1.Job{
			Id: 42, JobKey: "build", DisplayName: "build", State: "failed", Kind: "normal",
			Platform: "linux/amd64", Executor: "oci", Runner: "r-1",
		},
		Run: &apiv1.Run{Id: 9, Repo: "alice/demo", Workflow: "ci.yml", Ref: "refs/heads/main"},
		Attempts: []*apiv1.JobAttempt{
			{
				Id: 101, N: 1, Epoch: 1, Runner: "r-1", Outcome: "failed", ErrorClass: "user.oom",
				ExitCode: &exit137, Message: "OOM", Current: true,
				PrepareMs: 1200, StepMs: 65000, UploadMs: 400,
				PeakMemoryBytes: 512 << 20, OomKilled: true,
				CacheHits: map[string]bool{"git": true, "image": false, "runtime": true},
			},
		},
	}
	f.reply("GetJob", jobResp)

	txt := runApp(t, cfg, "", "job", "42")
	if txt.code != exitOK {
		t.Fatalf("kiln job 42 失败：code=%d stderr=%q", txt.code, txt.stderr)
	}
	for _, want := range []string{"分段耗时", "内存峰值", "缓存命中", "准备 1.2s / 步骤 1m5s / 上传 400ms", "[OOM]", "git:命中, image:未命中, runtime:命中"} {
		if !strings.Contains(txt.stdout, want) {
			t.Errorf("文本输出缺少 %q：\n%s", want, txt.stdout)
		}
	}

	f.reply("GetJob", jobResp)
	js := runApp(t, cfg, "", "job", "42", "--json")
	if js.code != exitOK {
		t.Fatalf("kiln job 42 --json 失败：code=%d stderr=%q", js.code, js.stderr)
	}
	var payload struct {
		Attempts []struct {
			PrepareMS       int64           `json:"prepare_ms"`
			StepMS          int64           `json:"step_ms"`
			UploadMS        int64           `json:"upload_ms"`
			PeakMemoryBytes int64           `json:"peak_memory_bytes"`
			OOMKilled       bool            `json:"oom_killed"`
			CacheHits       map[string]bool `json:"cache_hits"`
		} `json:"attempts"`
	}
	if err := json.Unmarshal([]byte(js.stdout), &payload); err != nil {
		t.Fatalf("解析 JSON 失败：%v\n%s", err, js.stdout)
	}
	if len(payload.Attempts) != 1 {
		t.Fatalf("attempts 数量不符：%d", len(payload.Attempts))
	}
	a := payload.Attempts[0]
	if a.PrepareMS != 1200 || a.StepMS != 65000 || a.UploadMS != 400 || a.PeakMemoryBytes != 512<<20 || !a.OOMKilled || !a.CacheHits["git"] || a.CacheHits["image"] {
		t.Fatalf("JSON 画像字段不符：%+v", a)
	}

	// 旧版空画像 attempt 不显示多余画像列
	f.reply("GetJob", &apiv1.GetJobResponse{
		Job:      &apiv1.Job{Id: 43, DisplayName: "legacy", State: "succeeded", Kind: "normal"},
		Attempts: []*apiv1.JobAttempt{{Id: 201, N: 1, Epoch: 1, Runner: "r-old", Outcome: "succeeded", Current: true}},
	})
	legacy := runApp(t, cfg, "", "job", "43")
	if legacy.code != exitOK || strings.Contains(legacy.stdout, "分段耗时") {
		t.Fatalf("旧数据不应输出画像列：code=%d stdout=%s", legacy.code, legacy.stdout)
	}
}
