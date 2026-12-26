package agentcfg

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	Path                    = ".kiln/agent/config.yml"
	DefaultInstructionsPath = ".kiln/agent/review.md"
	DefaultProvider         = "codex-cloud"

	TriggerParallel    = "parallel"
	TriggerAfterFastCI = "after_fast_ci"
	TriggerAfterFullCI = "after_full_ci"

	DefaultDebounceSeconds    = 15
	MaxDebounceSeconds        = 600
	DefaultMaxConcurrency     = 2
	MaxConcurrencyLimit       = 32
	DefaultBindTimeoutSeconds = 300
	MinBindTimeoutSeconds     = 30
	MaxBindTimeoutSeconds     = 3600
	DefaultTimeoutMinutes     = 60
	MaxTimeoutMinutes         = 180
	DefaultLostRetries        = 2
	MaxLostRetries            = 5
	MaxModelLen               = 128
)

var (
	providerSlugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	repoNameRE     = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
)

type Config struct {
	Version int    `yaml:"version"`
	Review  Review `yaml:"review"`
}

type Review struct {
	Enabled             *bool    `yaml:"enabled"`
	Provider            string   `yaml:"provider"`
	Model               string   `yaml:"model"`
	Instructions        string   `yaml:"instructions"`
	AllowedRepositories []string `yaml:"allowed_repositories"`
	Trigger             Trigger  `yaml:"trigger"`
	MaxConcurrency      *int     `yaml:"max_concurrency"`
	BindTimeoutSeconds  *int     `yaml:"bind_timeout_seconds"`
	TimeoutMinutes      *int     `yaml:"timeout_minutes"`
	LostRetries         *int     `yaml:"lost_retries"`
}

type Trigger struct {
	Mode            string   `yaml:"mode"`
	FastChecks      []string `yaml:"fast_checks"`
	DebounceSeconds *int     `yaml:"debounce_seconds"`
}

func (r Review) IsEnabled() bool {
	if r.Enabled == nil {
		return true
	}
	return *r.Enabled
}

func (r Review) Concurrency() int {
	if r.MaxConcurrency == nil {
		return DefaultMaxConcurrency
	}
	return *r.MaxConcurrency
}

func (r Review) BindTimeout() int {
	if r.BindTimeoutSeconds == nil {
		return DefaultBindTimeoutSeconds
	}
	return *r.BindTimeoutSeconds
}

func (r Review) Timeout() int {
	if r.TimeoutMinutes == nil {
		return DefaultTimeoutMinutes
	}
	return *r.TimeoutMinutes
}

func (r Review) Retries() int {
	if r.LostRetries == nil {
		return DefaultLostRetries
	}
	return *r.LostRetries
}

func (t Trigger) Debounce() int {
	if t.DebounceSeconds == nil {
		return DefaultDebounceSeconds
	}
	return *t.DebounceSeconds
}

func Parse(data []byte) (*Config, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("%s 不能为空", Path)
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var cfg Config
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("%s 解析失败：%w", Path, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s 只能包含一个 YAML 文档", Path)
	}
	if err := normalizeAndValidate(&cfg); err != nil {
		return nil, fmt.Errorf("%s：%w", Path, err)
	}
	return &cfg, nil
}

func normalizeAndValidate(cfg *Config) error {
	if cfg.Version != 1 && cfg.Version != 2 {
		return fmt.Errorf("version 必须是 1 或 2，实际 %d", cfg.Version)
	}
	r := &cfg.Review
	r.Provider = strings.ToLower(strings.TrimSpace(r.Provider))
	if r.Provider == "" {
		r.Provider = DefaultProvider
	}
	if !providerSlugRE.MatchString(r.Provider) {
		return fmt.Errorf("review.provider 无效：%q", r.Provider)
	}
	r.Model = strings.TrimSpace(r.Model)
	if len(r.Model) > MaxModelLen {
		return fmt.Errorf("review.model 长度不能超过 %d", MaxModelLen)
	}
	r.Instructions = strings.TrimSpace(r.Instructions)
	if r.Instructions == "" {
		r.Instructions = DefaultInstructionsPath
	}
	cleaned, err := cleanRepoPath(r.Instructions)
	if err != nil {
		return fmt.Errorf("review.instructions 无效：%w", err)
	}
	r.Instructions = cleaned
	if len(r.AllowedRepositories) > 0 {
		seen := make([]string, 0, len(r.AllowedRepositories))
		for _, raw := range r.AllowedRepositories {
			repo := strings.ToLower(strings.TrimSpace(raw))
			if repo == "*" {
				if !slices.Contains(seen, repo) {
					seen = append(seen, repo)
				}
				continue
			}
			if !repoNameRE.MatchString(repo) {
				return fmt.Errorf("review.allowed_repositories 无效：%q（应为 owner/repo）", raw)
			}
			if !slices.Contains(seen, repo) {
				seen = append(seen, repo)
			}
		}
		r.AllowedRepositories = seen
	}
	if err := validateTrigger(&r.Trigger); err != nil {
		return err
	}
	if r.MaxConcurrency != nil && (*r.MaxConcurrency < 1 || *r.MaxConcurrency > MaxConcurrencyLimit) {
		return fmt.Errorf("review.max_concurrency 必须在 1..%d 之间", MaxConcurrencyLimit)
	}
	if r.BindTimeoutSeconds != nil && (*r.BindTimeoutSeconds < MinBindTimeoutSeconds || *r.BindTimeoutSeconds > MaxBindTimeoutSeconds) {
		return fmt.Errorf("review.bind_timeout_seconds 必须在 %d..%d 之间", MinBindTimeoutSeconds, MaxBindTimeoutSeconds)
	}
	if r.TimeoutMinutes != nil && (*r.TimeoutMinutes < 1 || *r.TimeoutMinutes > MaxTimeoutMinutes) {
		return fmt.Errorf("review.timeout_minutes 必须在 1..%d 之间", MaxTimeoutMinutes)
	}
	if r.LostRetries != nil && (*r.LostRetries < 0 || *r.LostRetries > MaxLostRetries) {
		return fmt.Errorf("review.lost_retries 必须在 0..%d 之间", MaxLostRetries)
	}
	if r.BindTimeoutSeconds != nil && r.TimeoutMinutes != nil && *r.BindTimeoutSeconds > *r.TimeoutMinutes*60 {
		return errors.New("review.bind_timeout_seconds 不能大于 review.timeout_minutes * 60")
	}
	return nil
}

func validateTrigger(t *Trigger) error {
	t.Mode = strings.TrimSpace(t.Mode)
	if t.Mode == "" {
		t.Mode = TriggerParallel
	}
	switch t.Mode {
	case TriggerParallel, TriggerAfterFastCI, TriggerAfterFullCI:
	default:
		return fmt.Errorf("review.trigger.mode 只能是 %s、%s 或 %s，实际 %q",
			TriggerParallel, TriggerAfterFastCI, TriggerAfterFullCI, t.Mode)
	}
	if t.DebounceSeconds != nil && (*t.DebounceSeconds < 0 || *t.DebounceSeconds > MaxDebounceSeconds) {
		return fmt.Errorf("review.trigger.debounce_seconds 必须在 0..%d 之间", MaxDebounceSeconds)
	}
	out := make([]string, 0, len(t.FastChecks))
	for _, raw := range t.FastChecks {
		name := strings.TrimSpace(raw)
		if name == "" {
			return errors.New("review.trigger.fast_checks 不能包含空项")
		}
		if wf, job, hasSlash := strings.Cut(name, "/"); hasSlash && (wf == "" || job == "" || strings.Contains(job, "/")) {
			return fmt.Errorf("review.trigger.fast_checks 格式无效：%q（应为 workflow 或 workflow/job）", raw)
		}
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	t.FastChecks = out
	if t.Mode == TriggerAfterFastCI && len(t.FastChecks) == 0 {
		return errors.New("review.trigger.mode 为 after_fast_ci 时必须指定 fast_checks")
	}
	return nil
}

func cleanRepoPath(raw string) (string, error) {
	if strings.ContainsRune(raw, '\\') {
		return "", fmt.Errorf("不能包含反斜杠：%q", raw)
	}
	if strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("必须是仓库相对路径：%q", raw)
	}
	clean := path.Clean(raw)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("路径越界：%q", raw)
	}
	return clean, nil
}
