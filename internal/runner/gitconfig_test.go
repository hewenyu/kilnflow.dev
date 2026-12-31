package runner

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

var gitConfigCountCases = []string{
	"unset", "", " ", "0", "1", "2", "3", " 2", "\t2", "\n2", "\v2", "\f2", "\r2", "+2", "-0", "-2", "2 ", "02", "008",
	"00000000000002", "abc", "+", "-", "0x2", "2147483647", "2147483648", "99999999999", "00000000002147483648",
}

func imageConfig(count string) []string {
	env := []string{
		"GIT_CONFIG_KEY_0=img.a", "GIT_CONFIG_VALUE_0=1", "GIT_CONFIG_KEY_1=img.b", "GIT_CONFIG_VALUE_1=2",
		"GIT_CONFIG_KEY_2=img.c", "GIT_CONFIG_VALUE_2=3",
	}
	if count != "unset" {
		env = append(env, "GIT_CONFIG_COUNT="+count)
	}
	return env
}

func gitEnvBase(t *testing.T) []string {
	t.Helper()
	return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "GIT_CONFIG_NOSYSTEM=1", "LC_ALL=C"}
}

func gitRejectsCount(t *testing.T, count string) bool {
	t.Helper()
	cmd := exec.Command("git", "config", "--get-regexp", `^img\.`)
	cmd.Env, cmd.Dir = append(gitEnvBase(t), imageConfig(count)...), t.TempDir()
	out, _ := cmd.CombinedOutput()
	return strings.Contains(string(out), "bogus count") || strings.Contains(string(out), "too many entries")
}

func TestAppendGitConfigMatchesGit(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("需要 git")
	}
	for _, c := range gitConfigCountCases {
		env := map[string]string{}
		for _, kv := range imageConfig(c) {
			k, v, _ := strings.Cut(kv, "=")
			env[k] = v
		}
		before := len(env)
		n, ok := gitConfigCount(env["GIT_CONFIG_COUNT"])
		rejects := gitRejectsCount(t, c)
		if ok == rejects {
			t.Errorf("GIT_CONFIG_COUNT=%q：git 拒绝=%v，gitConfigCount ok=%v", c, rejects, ok)
			continue
		}
		appendGitConfig(env, [][2]string{{"kiln.k", "v"}})
		if rejects {
			if len(env) != before || (c != "unset" && env["GIT_CONFIG_COUNT"] != c) {
				t.Errorf("GIT_CONFIG_COUNT=%q（git 拒绝）：不应改动：%v", c, env)
			}
			continue
		}
		if env["GIT_CONFIG_KEY_"+strconv.Itoa(n)] != "kiln.k" || env["GIT_CONFIG_COUNT"] != strconv.Itoa(n+1) {
			t.Errorf("GIT_CONFIG_COUNT=%q：Kiln 的项应在第 %d 项：%v", c, n, env)
		}
	}
}
