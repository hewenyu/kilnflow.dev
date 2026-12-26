package agentcfg

import (
	"slices"
	"strings"
	"testing"
)

func TestParseDefaultsAndOpenProvider(t *testing.T) {
	t.Parallel()
	cfg, err := Parse([]byte(`
version: 2
review:
  provider: grok-cloud
  model: grok-4-review
  allowed_repositories:
    - Owner/Repo
    - owner/repo
`))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Review.IsEnabled() {
		t.Fatal("默认应启用审计")
	}
	if cfg.Review.Provider != "grok-cloud" || cfg.Review.Model != "grok-4-review" {
		t.Fatalf("开放 provider/model 不应受枚举限制：%+v", cfg.Review)
	}
	if cfg.Review.Instructions != DefaultInstructionsPath {
		t.Fatalf("instructions = %q，期望 %q", cfg.Review.Instructions, DefaultInstructionsPath)
	}
	if cfg.Review.Trigger.Mode != TriggerParallel || cfg.Review.Trigger.Debounce() != DefaultDebounceSeconds {
		t.Fatalf("trigger 默认值不对：%+v", cfg.Review.Trigger)
	}
	if !slices.Equal(cfg.Review.AllowedRepositories, []string{"owner/repo"}) {
		t.Fatalf("allowed_repositories 应小写去重：%v", cfg.Review.AllowedRepositories)
	}
	if cfg.Review.Concurrency() != DefaultMaxConcurrency || cfg.Review.BindTimeout() != DefaultBindTimeoutSeconds ||
		cfg.Review.Timeout() != DefaultTimeoutMinutes || cfg.Review.Retries() != DefaultLostRetries {
		t.Fatalf("默认调度参数不对：%+v", cfg.Review)
	}
}

func TestParseDefaultProviderAndV1(t *testing.T) {
	t.Parallel()
	cfg, err := Parse([]byte("version: 1\nreview:\n  enabled: false\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Review.IsEnabled() {
		t.Fatal("enabled: false 应生效")
	}
	if cfg.Review.Provider != DefaultProvider {
		t.Fatalf("provider = %q，期望 %q", cfg.Review.Provider, DefaultProvider)
	}
}

func TestParseRejectsInvalid(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		yml  string
		want string
	}{
		{"空内容", "", "不能为空"},
		{"未知字段", "version: 2\nunknown: 1\n", "field unknown not found"},
		{"错误版本", "version: 3\n", "version 必须是 1 或 2"},
		{"越界说明路径", "version: 2\nreview:\n  instructions: ../secret.md\n", "路径越界"},
		{"绝对说明路径", "version: 2\nreview:\n  instructions: /etc/passwd\n", "必须是仓库相对路径"},
		{"无效 provider", "version: 2\nreview:\n  provider: 'bad provider!'\n", "review.provider 无效"},
		{"after_fast_ci 缺 fast_checks", "version: 2\nreview:\n  trigger:\n    mode: after_fast_ci\n", "必须指定 fast_checks"},
		{"fast_checks 格式无效", "version: 2\nreview:\n  trigger:\n    mode: after_fast_ci\n    fast_checks: [a/b/c]\n", "fast_checks 格式无效"},
		{"bind_timeout 大于总超时", "version: 2\nreview:\n  timeout_minutes: 1\n  bind_timeout_seconds: 120\n", "不能大于"},
		{"无效仓库名", "version: 2\nreview:\n  allowed_repositories: [not-a-repo]\n", "allowed_repositories 无效"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := Parse([]byte(tc.yml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("期望包含 %q 的错误，实际 %v", tc.want, err)
			}
		})
	}
}
