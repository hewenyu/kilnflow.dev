package cloudreview

import (
	"strings"
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/agentcfg"
)

func allVerifiedEvidence(p Policy) []PolicyEvidence {
	return []PolicyEvidence{
		{Field: "model", Status: EvidenceVerified, ObservedValue: p.Model, Source: "codex_api"},
		{Field: "reasoning_effort", Status: EvidenceVerified, ObservedValue: p.ReasoningEffort, Source: "codex_api"},
		{Field: "service_tier", Status: EvidenceVerified, ObservedValue: p.ServiceTier, Source: "codex_api"},
		{Field: "execution_mode", Status: EvidenceVerified, ObservedValue: p.ExecutionMode, Source: "codex_api"},
	}
}

func TestDefaultAndMergePolicy(t *testing.T) {
	t.Parallel()
	def := DefaultPolicy()
	if def.Model != DefaultModel || def.ReasoningEffort != agentcfg.EffortXHigh ||
		def.ServiceTier != agentcfg.TierStandard || def.ExecutionMode != agentcfg.ExecStandard ||
		def.ModelVerification != agentcfg.ModelVerifyWarn {
		t.Errorf("unexpected default policy: %+v", def)
	}
	repoCfg := &agentcfg.ReviewExecution{
		ReasoningEffort: agentcfg.EffortMax,
		ServiceTier:     agentcfg.TierStandard,
	}
	fromRepo := MergePolicy(def, repoCfg, nil)
	if fromRepo.Model != DefaultModel || fromRepo.ReasoningEffort != agentcfg.EffortMax ||
		fromRepo.ServiceTier != agentcfg.TierStandard || fromRepo.ExecutionMode != agentcfg.ExecStandard ||
		fromRepo.ModelVerification != agentcfg.ModelVerifyWarn {
		t.Errorf("unexpected repo-merged policy: %+v", fromRepo)
	}
	merged := MergePolicy(def,
		&agentcfg.ReviewExecution{ReasoningEffort: agentcfg.EffortXHigh, ServiceTier: agentcfg.TierFast},
		&PolicyOverride{ExecutionMode: agentcfg.ExecPersistent, ModelVerification: agentcfg.ModelVerifyEnforce},
	)
	if merged.Model != DefaultModel || merged.ReasoningEffort != agentcfg.EffortXHigh ||
		merged.ServiceTier != agentcfg.TierFast || merged.ExecutionMode != agentcfg.ExecPersistent ||
		merged.ModelVerification != agentcfg.ModelVerifyEnforce {
		t.Errorf("unexpected merged policy: %+v", merged)
	}
}

func TestValidatePolicyCombination(t *testing.T) {
	t.Parallel()
	models := defaultSupportedModels()
	cases := []struct {
		name    string
		policy  Policy
		wantErr string
	}{
		{"xhigh fast persistent", Policy{DefaultModel, agentcfg.EffortXHigh, agentcfg.TierFast, agentcfg.ExecPersistent, agentcfg.ModelVerifyWarn}, ""},
		{"max standard", Policy{DefaultModel, agentcfg.EffortMax, agentcfg.TierStandard, agentcfg.ExecStandard, agentcfg.ModelVerifyEnforce}, ""},
		{"ultra persistent", Policy{DefaultModel, agentcfg.EffortUltra, agentcfg.TierStandard, agentcfg.ExecPersistent, agentcfg.ModelVerifyWarn}, ""},
		{"unknown model", Policy{"unknown-model", agentcfg.EffortHigh, agentcfg.TierStandard, agentcfg.ExecStandard, agentcfg.ModelVerifyWarn}, "unsupported_model"},
		{"max plus fast rejected", Policy{DefaultModel, agentcfg.EffortMax, agentcfg.TierFast, agentcfg.ExecStandard, agentcfg.ModelVerifyWarn}, "unsupported_combination"},
		{"ultra plus fast rejected", Policy{DefaultModel, agentcfg.EffortUltra, agentcfg.TierFast, agentcfg.ExecStandard, agentcfg.ModelVerifyWarn}, "unsupported_combination"},
		{"invalid verification mode", Policy{DefaultModel, agentcfg.EffortHigh, agentcfg.TierStandard, agentcfg.ExecStandard, "strict"}, "invalid_model_verification"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidatePolicyCombination(models, tc.policy)
			if tc.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestVerifySessionPolicy(t *testing.T) {
	t.Parallel()
	base := DefaultPolicy()
	enforce := base
	enforce.ModelVerification = agentcfg.ModelVerifyEnforce

	t.Run("all verified match", func(t *testing.T) {
		t.Parallel()
		ok, unv, reason := VerifySessionPolicy(base, &base, allVerifiedEvidence(base))
		if !ok || len(unv) != 0 || reason != "" {
			t.Fatalf("got ok=%v unv=%v reason=%q", ok, unv, reason)
		}
	})
	t.Run("missing declaration blocked", func(t *testing.T) {
		t.Parallel()
		ok, _, reason := VerifySessionPolicy(base, nil, allVerifiedEvidence(base))
		if ok || !strings.Contains(reason, "missing_declared_selection") {
			t.Fatalf("got ok=%v reason=%q", ok, reason)
		}
	})
	t.Run("declared mismatch blocked even in warn", func(t *testing.T) {
		t.Parallel()
		decl := base
		decl.ReasoningEffort = agentcfg.EffortLow
		ok, _, reason := VerifySessionPolicy(base, &decl, allVerifiedEvidence(base))
		if ok || !strings.Contains(reason, "declared_mismatch") {
			t.Fatalf("got ok=%v reason=%q", ok, reason)
		}
	})
	t.Run("observed mismatch blocked even in warn", func(t *testing.T) {
		t.Parallel()
		ev := allVerifiedEvidence(base)
		ev[1].ObservedValue = agentcfg.EffortMedium
		ok, _, reason := VerifySessionPolicy(base, &base, ev)
		if ok || !strings.Contains(reason, "effective_mismatch") {
			t.Fatalf("got ok=%v reason=%q", ok, reason)
		}
	})
	t.Run("platform_unexposed allowed in warn", func(t *testing.T) {
		t.Parallel()
		ev := allVerifiedEvidence(base)
		ev[2] = PolicyEvidence{Field: "service_tier", Status: EvidenceUnexposed}
		ok, unv, reason := VerifySessionPolicy(base, &base, ev)
		if !ok || len(unv) != 1 || unv[0] != "service_tier" || reason != "" {
			t.Fatalf("got ok=%v unv=%v reason=%q", ok, unv, reason)
		}
	})
	t.Run("platform_unexposed blocked in enforce", func(t *testing.T) {
		t.Parallel()
		ev := allVerifiedEvidence(enforce)
		ev[2] = PolicyEvidence{Field: "service_tier", Status: EvidenceUnexposed}
		ok, unv, reason := VerifySessionPolicy(enforce, &enforce, ev)
		if ok || len(unv) != 1 || unv[0] != "service_tier" || !strings.Contains(reason, "unverified_fields_enforced") {
			t.Fatalf("got ok=%v unv=%v reason=%q", ok, unv, reason)
		}
	})
	t.Run("collection_error blocked even in warn", func(t *testing.T) {
		t.Parallel()
		ev := allVerifiedEvidence(base)
		ev[0] = PolicyEvidence{Field: "model", Status: EvidenceError, Detail: "timeout"}
		ok, _, reason := VerifySessionPolicy(base, &base, ev)
		if ok || !strings.Contains(reason, "collection_error") {
			t.Fatalf("got ok=%v reason=%q", ok, reason)
		}
	})
	t.Run("missing evidence field blocked", func(t *testing.T) {
		t.Parallel()
		ev := allVerifiedEvidence(base)[:3]
		ok, _, reason := VerifySessionPolicy(base, &base, ev)
		if ok || !strings.Contains(reason, "missing_evidence") {
			t.Fatalf("got ok=%v reason=%q", ok, reason)
		}
	})
	t.Run("duplicate evidence field blocked", func(t *testing.T) {
		t.Parallel()
		ev := append(allVerifiedEvidence(base), PolicyEvidence{Field: "model", Status: EvidenceUnexposed})
		ok, _, reason := VerifySessionPolicy(base, &base, ev)
		if ok || !strings.Contains(reason, "duplicate_evidence") {
			t.Fatalf("got ok=%v reason=%q", ok, reason)
		}
	})
}
