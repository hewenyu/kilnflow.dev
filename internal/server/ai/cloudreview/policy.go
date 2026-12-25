package cloudreview

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/hewenyu/kilnflow.dev/internal/agentcfg"
)

const (
	RiskStandard = "standard"
	RiskHigh     = "high"
	RiskDeep     = "deep"

	DefaultModel      = "GPT-6.3-Astra"
	EvidenceVerified  = "verified"
	EvidenceUnexposed = "platform_unexposed"
	EvidenceError     = "collection_error"
)

type ModelCapability struct {
	Model          string
	AllowedEfforts []string
	AllowedTiers   []string
	AllowedModes   []string
	MaxFastEffort  string
}

func defaultSupportedModels() []ModelCapability {
	return []ModelCapability{
		{
			Model: DefaultModel,
			AllowedEfforts: []string{
				agentcfg.EffortLow, agentcfg.EffortMedium, agentcfg.EffortHigh,
				agentcfg.EffortXHigh, agentcfg.EffortMax, agentcfg.EffortUltra,
			},
			AllowedTiers:  []string{agentcfg.TierStandard, agentcfg.TierFast},
			AllowedModes:  []string{agentcfg.ExecStandard, agentcfg.ExecPersistent},
			MaxFastEffort: agentcfg.EffortXHigh,
		},
	}
}

type Policy struct {
	Model             string `json:"model"`
	ReasoningEffort   string `json:"reasoning_effort"`
	ServiceTier       string `json:"service_tier"`
	ExecutionMode     string `json:"execution_mode"`
	ModelVerification string `json:"model_verification"`
}

type PolicyOverride struct {
	Model             string `json:"model,omitempty"`
	ReasoningEffort   string `json:"reasoning_effort,omitempty"`
	ServiceTier       string `json:"service_tier,omitempty"`
	ExecutionMode     string `json:"execution_mode,omitempty"`
	ModelVerification string `json:"model_verification,omitempty"`
}

type PolicyEvidence struct {
	Field         string `json:"field"`
	Status        string `json:"status"`
	ObservedValue string `json:"observed_value,omitempty"`
	Source        string `json:"source,omitempty"`
	Detail        string `json:"detail,omitempty"`
}

type PolicySnapshot struct {
	RiskTier         string           `json:"risk_tier"`
	Requested        Policy           `json:"requested"`
	Declared         *Policy          `json:"declared,omitempty"`
	Evidence         []PolicyEvidence `json:"evidence,omitempty"`
	UnverifiedFields []string         `json:"unverified_fields,omitempty"`
	Verified         bool             `json:"verified"`
	BlockReason      string           `json:"block_reason,omitempty"`
}

var highRiskPrefixes = []string{
	"migrations/",
	"internal/archtest/",
	"internal/server/auth/",
	"internal/secretbox/",
	"internal/server/runnerauth/",
	"internal/server/gitcred/",
	".kiln/",
	"AGENTS.md",
	"docs/decisions.md",
}

func ClassifyRisk(paths []string, explicit string) string {
	switch explicit {
	case RiskHigh, RiskDeep, RiskStandard:
		return explicit
	}
	for _, p := range paths {
		norm := strings.TrimPrefix(p, "./")
		for _, prefix := range highRiskPrefixes {
			if norm == prefix || strings.HasPrefix(norm, prefix) {
				return RiskHigh
			}
		}
	}
	return RiskStandard
}

func DefaultPolicyForRisk(risk string) Policy {
	effort := agentcfg.EffortXHigh
	switch risk {
	case RiskHigh:
		effort = agentcfg.EffortMax
	case RiskDeep:
		effort = agentcfg.EffortUltra
	}
	return Policy{
		Model:             DefaultModel,
		ReasoningEffort:   effort,
		ServiceTier:       agentcfg.TierStandard,
		ExecutionMode:     agentcfg.ExecStandard,
		ModelVerification: agentcfg.ModelVerifyWarn,
	}
}

func MergePolicy(serverDefault Policy, repoCfg *agentcfg.ReviewExecution, override *PolicyOverride) Policy {
	p := serverDefault
	if repoCfg != nil {
		p.Model = cmp.Or(repoCfg.Model, p.Model)
		p.ReasoningEffort = cmp.Or(repoCfg.ReasoningEffort, p.ReasoningEffort)
		p.ServiceTier = cmp.Or(repoCfg.ServiceTier, p.ServiceTier)
		p.ExecutionMode = cmp.Or(repoCfg.ExecutionMode, p.ExecutionMode)
		p.ModelVerification = cmp.Or(repoCfg.ModelVerification, p.ModelVerification)
	}
	if override != nil {
		p.Model = cmp.Or(override.Model, p.Model)
		p.ReasoningEffort = cmp.Or(override.ReasoningEffort, p.ReasoningEffort)
		p.ServiceTier = cmp.Or(override.ServiceTier, p.ServiceTier)
		p.ExecutionMode = cmp.Or(override.ExecutionMode, p.ExecutionMode)
		p.ModelVerification = cmp.Or(override.ModelVerification, p.ModelVerification)
	}
	return p
}

var effortRank = map[string]int{
	agentcfg.EffortLow:    1,
	agentcfg.EffortMedium: 2,
	agentcfg.EffortHigh:   3,
	agentcfg.EffortXHigh:  4,
	agentcfg.EffortMax:    5,
	agentcfg.EffortUltra:  6,
}

func ValidatePolicyCombination(models []ModelCapability, p Policy) error {
	var capItem *ModelCapability
	for i := range models {
		if models[i].Model == p.Model {
			capItem = &models[i]
			break
		}
	}
	if capItem == nil {
		return fmt.Errorf("unsupported_model: model %q is not allowed", p.Model)
	}
	if !slices.Contains(capItem.AllowedEfforts, p.ReasoningEffort) {
		return fmt.Errorf("unsupported_effort: reasoning_effort %q is not allowed for model %q", p.ReasoningEffort, p.Model)
	}
	if !slices.Contains(capItem.AllowedTiers, p.ServiceTier) {
		return fmt.Errorf("unsupported_tier: service_tier %q is not allowed for model %q", p.ServiceTier, p.Model)
	}
	if !slices.Contains(capItem.AllowedModes, p.ExecutionMode) {
		return fmt.Errorf("unsupported_mode: execution_mode %q is not allowed for model %q", p.ExecutionMode, p.Model)
	}
	if p.ServiceTier == agentcfg.TierFast && capItem.MaxFastEffort != "" {
		if effortRank[p.ReasoningEffort] > effortRank[capItem.MaxFastEffort] {
			return fmt.Errorf("unsupported_combination: %s with service_tier=fast is not supported (max fast effort is %s)",
				p.ReasoningEffort, capItem.MaxFastEffort)
		}
	}
	if p.ModelVerification != agentcfg.ModelVerifyWarn && p.ModelVerification != agentcfg.ModelVerifyEnforce {
		return fmt.Errorf("invalid_model_verification: %q must be warn or enforce", p.ModelVerification)
	}
	return nil
}

// VerifySessionPolicy 核验会话启动声明与平台证据：声明不符、采集故障或已知生效值不符在 warn/enforce 下均阻塞；
// 仅已确认平台不暴露的字段在 warn 模式下放行并记录未验证字段。
func VerifySessionPolicy(requested Policy, declared *Policy, evidence []PolicyEvidence) (ok bool, unverified []string, reason string) {
	if declared == nil {
		return false, nil, "missing_declared_selection: session binding must declare launch policy"
	}
	checks := []struct {
		field string
		want  string
		got   string
	}{
		{"model", requested.Model, declared.Model},
		{"reasoning_effort", requested.ReasoningEffort, declared.ReasoningEffort},
		{"service_tier", requested.ServiceTier, declared.ServiceTier},
		{"execution_mode", requested.ExecutionMode, declared.ExecutionMode},
	}
	wantByField := make(map[string]string, len(checks))
	for _, c := range checks {
		wantByField[c.field] = c.want
		if c.got == "" {
			return false, nil, fmt.Sprintf("missing_declared_field: %s is required in launch declaration", c.field)
		}
		if c.got != c.want {
			return false, nil, fmt.Sprintf("declared_mismatch: %s requested %q but declared %q", c.field, c.want, c.got)
		}
	}
	seen := map[string]bool{}
	for _, ev := range evidence {
		want, known := wantByField[ev.Field]
		if !known {
			continue
		}
		if seen[ev.Field] {
			return false, nil, "duplicate_evidence: multiple entries for " + ev.Field
		}
		seen[ev.Field] = true
		switch ev.Status {
		case EvidenceVerified:
			if ev.ObservedValue == "" {
				return false, nil, fmt.Sprintf("missing_observed_value: %s marked verified without observed_value", ev.Field)
			}
			if ev.ObservedValue != want {
				return false, nil, fmt.Sprintf("effective_mismatch: %s requested %q but observed %q", ev.Field, want, ev.ObservedValue)
			}
		case EvidenceUnexposed:
			unverified = append(unverified, ev.Field)
		case EvidenceError:
			return false, nil, fmt.Sprintf("collection_error: %s evidence collection failed (%s)", ev.Field, ev.Detail)
		default:
			return false, nil, fmt.Sprintf("invalid_evidence_status: %s has unknown status %q", ev.Field, ev.Status)
		}
	}
	for _, c := range checks {
		if !seen[c.field] {
			return false, nil, "missing_evidence: no platform evidence provided for " + c.field
		}
	}
	slices.Sort(unverified)
	if len(unverified) > 0 && requested.ModelVerification == agentcfg.ModelVerifyEnforce {
		return false, unverified, "unverified_fields_enforced: platform did not expose " + strings.Join(unverified, ",")
	}
	return true, unverified, ""
}
