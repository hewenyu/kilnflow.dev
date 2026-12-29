package runner

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
)

func TestOCIBuildkitPathAndLimits(t *testing.T) {
	o := &ociExec{name: "kiln-7", imagePath: "/usr/bin:/bin", cpu: 1.5, memory: 1 << 30, label: runnerLabelValue(testRunnerID)}
	if o.basePath() != "/usr/bin:/bin" {
		t.Fatalf("没有 buildkit 时 PATH 不变：%s", o.basePath())
	}
	o.buildkitImage = "moby/buildkit@sha256:abc"
	if !strings.HasPrefix(o.basePath(), ociBuildkitDir+":") {
		t.Fatalf("buildctl 应在 PATH 最前面：%s", o.basePath())
	}
	if got := o.limitArgs(); !slices.Equal(got, []string{"--cpus", "1.50", "--memory", "1073741824"}) {
		t.Fatalf("limitArgs = %v", got)
	}
	c, v := o.buildkitNames()
	if c != "kiln-7-buildkitd" || v != "kiln-7-buildkit" {
		t.Fatalf("names = %s %s", c, v)
	}
}

func TestParseBuildkitSlotFile(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		wantOK   bool
		wantRepo int64
		wantPlat string
		wantVol  string
	}{
		{name: "state-42-linux-arm64-0.lock", wantOK: true, wantRepo: 42, wantPlat: "linux/arm64", wantVol: "kiln-bk-42-linux-arm64-0"},
		{name: "state-0-native-2.lock", wantOK: true, wantRepo: 0, wantPlat: "native", wantVol: "kiln-bk-0-native-2"},
		{name: "state-7-linux-amd64-12.lock", wantOK: true, wantRepo: 7, wantPlat: "linux/amd64", wantVol: "kiln-bk-7-linux-amd64-12"},
		{name: "cccccccccccc-linux-s390x", wantOK: false},
		{name: "state-.lock", wantOK: false},
		{name: "state-abc-linux-amd64-0.lock", wantOK: false},
		{name: "state-42--0.lock", wantOK: false},
		{name: "state-42-linux-amd64-x.lock", wantOK: false},
		{name: "state-42-linux-amd64--1.lock", wantOK: false},
	}
	for _, tc := range cases {
		repo, plat, vol, ok := parseBuildkitSlotFile(tc.name)
		if ok != tc.wantOK || repo != tc.wantRepo || plat != tc.wantPlat || vol != tc.wantVol {
			t.Errorf("parseBuildkitSlotFile(%q) = (%d, %q, %q, %v)，期望 (%d, %q, %q, %v)",
				tc.name, repo, plat, vol, ok, tc.wantRepo, tc.wantPlat, tc.wantVol, tc.wantOK)
		}
	}
}

func buildkitJobSpec(attemptID, repoID int64, platform string) *runnerv1.JobSpec {
	return &runnerv1.JobSpec{
		Ref:      &runnerv1.AttemptRef{AttemptId: attemptID, Epoch: 1},
		Source:   &runnerv1.Source{RepoId: repoID},
		Executor: &runnerv1.ExecutorSpec{Kind: "oci", Image: "golang@sha256:abc", Platform: platform},
	}
}

// 并发 BuildKit job 按 (repo, platform) 自动分配独立槽位；释放后刷新 mtime 并可复用已有缓存卷。
func TestBuildkitSlotConcurrencyAndReuse(t *testing.T) {
	t.Parallel()
	docker, calls := fakeDocker(t)
	log := newTestShipper(t, newFakeServer(t))
	defer log.Close()
	cache := t.TempDir()
	image := "moby/buildkit@sha256:" + strings.Repeat("b", 64)

	o1 := newOCIExec(docker, newTestDirs(t), buildkitJobSpec(1, 42, "linux/amd64"), testRunnerID)
	o2 := newOCIExec(docker, newTestDirs(t), buildkitJobSpec(2, 42, "linux/amd64"), testRunnerID)
	if err := o1.prepareBuildkitClient(t.Context(), image, cache, log); err != nil {
		t.Fatal(err)
	}
	if err := o2.prepareBuildkitClient(t.Context(), image, cache, log); err != nil {
		t.Fatal(err)
	}
	if err := o1.startBuildkit(t.Context(), log); err != nil {
		t.Fatal(err)
	}
	if err := o2.startBuildkit(t.Context(), log); err != nil {
		t.Fatal(err)
	}
	slot0 := filepath.Join(cache, "state-42-linux-amd64-0.lock")
	slot1 := filepath.Join(cache, "state-42-linux-amd64-1.lock")
	if o1.buildkitSlotLock != slot0 || o2.buildkitSlotLock != slot1 {
		t.Fatalf("槽位分配 = %q, %q，期望 slot0 与 slot1", o1.buildkitSlotLock, o2.buildkitSlotLock)
	}

	// 将 slot0 mtime 回拨，确认 destroy 会刷新它并释放锁
	old := time.Now().Add(-3 * time.Hour)
	if err := os.Chtimes(slot0, old, old); err != nil {
		t.Fatal(err)
	}
	o1.destroy(t.Context())
	st, err := os.Stat(slot0)
	if err != nil {
		t.Fatal(err)
	}
	if !st.ModTime().After(old.Add(time.Hour)) {
		t.Errorf("destroy 后应刷新槽位锁 mtime：实际 %v，回拨时间 %v", st.ModTime(), old)
	}

	// 第 3 个 job 应复用已释放的 slot0 及其缓存卷（不再 volume create）
	o3 := newOCIExec(docker, newTestDirs(t), buildkitJobSpec(3, 42, "linux/amd64"), testRunnerID)
	if err := o3.prepareBuildkitClient(t.Context(), image, cache, log); err != nil {
		t.Fatal(err)
	}
	if err := o3.startBuildkit(t.Context(), log); err != nil {
		t.Fatal(err)
	}
	if o3.buildkitSlotLock != slot0 {
		t.Errorf("第 3 个 job 应复用 slot0，实际 %q", o3.buildkitSlotLock)
	}
	o2.destroy(t.Context())
	o3.destroy(t.Context())

	got := dockerCalls(t, calls)
	createSlot0Count := 0
	for _, c := range got {
		if c == "volume create --label dev.kiln.buildkit-cache=1 kiln-bk-42-linux-amd64-0" {
			createSlot0Count++
		}
		if strings.HasPrefix(c, "volume rm -f kiln-bk-") {
			t.Errorf("正常结束不应删除持久化缓存卷：%s", c)
		}
	}
	if createSlot0Count != 1 {
		t.Errorf("kiln-bk-42-linux-amd64-0 应只创建一次，实际 %d 次：\n%s", createSlot0Count, strings.Join(got, "\n"))
	}
	wantCalls(t, got, []string{
		"volume create --label dev.kiln.buildkit-cache=1 kiln-bk-42-linux-amd64-0",
		"volume create --label dev.kiln.buildkit-cache=1 kiln-bk-42-linux-amd64-1",
		"volume inspect kiln-bk-42-linux-amd64-0",
	})
}

// 复用已存在的 BuildKit 缓存卷启动失败时（如断电损坏 metadata_v2.db），自动清理失败容器并重建缓存卷重试一次；
// 全新创建的缓存卷启动失败时不误删重建。
func TestBuildkitCorruptedVolumeSelfHeal(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("mock docker 脚本需要 /bin/sh")
	}
	image := "moby/buildkit@sha256:" + strings.Repeat("e", 64)

	t.Run("复用损坏卷自愈", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		bin, callsLog := filepath.Join(dir, "docker"), filepath.Join(dir, "calls.log")
		corruptMarker := filepath.Join(dir, "corrupt")
		mustWrite(t, corruptMarker, "dirty")
		script := `#!/bin/sh
printf '%s\n' "$*" >> '` + callsLog + `'
case "$1 $2" in
"image inspect") echo sha256:abc ;;
"create "*) echo cid123 ;;
"cp "*) : > "$3" ;;
"volume inspect") exit 0 ;;
"volume rm") rm -f '` + corruptMarker + `' ;;
"exec "*)
  if [ -f '` + corruptMarker + `' ]; then
    echo "corrupted metadata_v2.db" >&2
    exit 1
  fi ;;
"inspect --format")
  if [ -f '` + corruptMarker + `' ]; then
    echo "exited"
  else
    echo "running"
  fi ;;
esac
exit 0
`
		if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		log := newTestShipper(t, newFakeServer(t))
		defer log.Close()
		o := newOCIExec(bin, newTestDirs(t), buildkitJobSpec(5, 9, "linux/amd64"), testRunnerID)
		if err := o.prepareBuildkitClient(t.Context(), image, t.TempDir(), log); err != nil {
			t.Fatal(err)
		}
		if err := o.startBuildkit(t.Context(), log); err != nil {
			t.Fatalf("自愈重试应成功：%v", err)
		}
		o.destroy(t.Context())
		if exists(corruptMarker) {
			t.Error("损坏缓存卷应已删除重建")
		}
		wantCalls(t, dockerCalls(t, callsLog), []string{
			"volume inspect kiln-bk-9-linux-amd64-0",
			"rm -f -v kiln-5-buildkitd",
			"volume rm -f kiln-bk-9-linux-amd64-0",
			"volume create --label dev.kiln.buildkit-cache=1 kiln-bk-9-linux-amd64-0",
			"exec kiln-5-buildkitd buildctl --addr unix:///run/buildkit/buildkitd.sock debug workers",
		})
	})

	t.Run("全新卷失败不重建重试", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		bin, callsLog := filepath.Join(dir, "docker"), filepath.Join(dir, "calls.log")
		script := `#!/bin/sh
printf '%s\n' "$*" >> '` + callsLog + `'
case "$1 $2" in
"image inspect") echo sha256:abc ;;
"create "*) echo cid123 ;;
"cp "*) : > "$3" ;;
"volume inspect") exit 1 ;;
"exec "*) exit 1 ;;
"inspect --format") echo "exited" ;;
esac
exit 0
`
		if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		log := newTestShipper(t, newFakeServer(t))
		defer log.Close()
		o := newOCIExec(bin, newTestDirs(t), buildkitJobSpec(6, 9, "linux/amd64"), testRunnerID)
		if err := o.prepareBuildkitClient(t.Context(), image, t.TempDir(), log); err != nil {
			t.Fatal(err)
		}
		if err := o.startBuildkit(t.Context(), log); err == nil {
			t.Fatal("全新卷启动失败时应直接报错")
		}
		o.destroy(t.Context())
		for _, c := range dockerCalls(t, callsLog) {
			if c == "volume rm -f kiln-bk-9-linux-amd64-0" {
				t.Errorf("全新卷失败不应删除重建缓存卷：%s", c)
			}
		}
	})
}
