package workflow

import (
	"slices"
	"testing"
)

func TestExpandOverrideDropsUnusedSecret(t *testing.T) {
	src := `on: push
env:
  TOKEN: ${{ secrets.PROD }}
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    env:
      TOKEN: local
    steps:
      - run: test "$TOKEN" = local
  keep:
    runs-on: linux/arm64
    cache: false
    env:
      TOKEN: local
    steps:
      - run: echo hi
        env:
          OTHER: ${{ secrets.PROD }}
`
	p := mustExpand(t, src, ctx())
	check := planJob(t, p, "check")
	if check.Spec.Env["TOKEN"] != "local" {
		t.Fatalf("env = %v", check.Spec.Env)
	}
	if len(check.Spec.Secrets) != 0 {
		t.Errorf("覆盖后的 job 仍收集 secret：%v", check.Spec.Secrets)
	}
	keep := planJob(t, p, "keep")
	if !slices.Equal(keep.Spec.Secrets, []string{"PROD"}) {
		t.Errorf("步骤仍引用时 Secrets = %v", keep.Spec.Secrets)
	}

	bot := ctx()
	bot.SenderIsBot = true
	bp := mustExpand(t, src, bot)
	if got := planJob(t, bp, "check").SkipReason; got != "" {
		t.Errorf("覆盖后的 job 被 Bot 规则跳过：%q", got)
	}
	if got := planJob(t, bp, "keep").SkipReason; got == "" {
		t.Error("仍引用 secret 的 job 在 Bot 触发时没有跳过")
	}
}

func TestReferencedSecretsIgnoresStaleList(t *testing.T) {
	spec := Spec{
		Env:     map[string]string{"TOKEN": "local"},
		Secrets: []string{"PROD", "STEP", "P12", "P12_PASSWORD", "REG", "SITE"},
		Steps:   []StepSpec{{Env: map[string]string{"OTHER": "${{ secrets.STEP }}"}}},
		Signing: &Signing{Certificates: []SigningCertificate{{P12: "${{ secrets.P12 }}", Password: "${{ secrets.P12_PASSWORD }}"}}},
		Release: &Release{
			Images:  []ImageTarget{{Username: "bot", Password: "${{ secrets.REG }}"}},
			Uploads: []UploadTarget{{Token: "${{ secrets.SITE }}"}},
		},
	}
	want := []string{"P12", "P12_PASSWORD", "REG", "SITE", "STEP"}
	if got := ReferencedSecrets(spec); !slices.Equal(got, want) {
		t.Errorf("ReferencedSecrets = %v，期望 %v", got, want)
	}
	literal := Spec{Env: map[string]string{"TEMPLATE": "${{secrets.EXAMPLE}}"}}
	if got := ReferencedSecrets(literal); len(got) != 0 {
		t.Errorf("普通文本被当成 secret：%v", got)
	}
	spaced := Spec{
		Env:     map[string]string{"TEMPLATE": "${{ secrets.EXAMPLE }}"},
		Secrets: nil,
	}
	if got := ReferencedSecrets(spaced); len(got) != 0 {
		t.Errorf("未记入 Secrets 的占位符文本被当成 secret：%v", got)
	}
}

func TestExpandLiteralTemplateIsNotSecret(t *testing.T) {
	pc := ctx()
	pc.SenderIsBot = true
	pc.Vars = func(string) map[string]string {
		return map[string]string{"EXAMPLE": "${{secrets.EXAMPLE}}"}
	}
	p := mustExpand(t, `on: push
jobs:
  docs:
    runs-on: linux/arm64
    cache: false
    env:
      TEMPLATE: ${{ vars.EXAMPLE }}
    steps:
      - run: echo docs
`, pc)
	j := planJob(t, p, "docs")
	if j.Spec.Env["TEMPLATE"] != "${{secrets.EXAMPLE}}" {
		t.Fatalf("变量值没有原样保留：%q", j.Spec.Env["TEMPLATE"])
	}
	if len(j.Spec.Secrets) != 0 || j.SkipReason != "" {
		t.Errorf("普通变量文本被当成 secret：secrets=%v skip=%q", j.Spec.Secrets, j.SkipReason)
	}
}

func TestExpandSpacedLiteralTemplateIsNotSecret(t *testing.T) {
	pc := ctx()
	pc.SenderIsBot = true
	pc.Vars = func(string) map[string]string {
		return map[string]string{"EXAMPLE": "${{ secrets.EXAMPLE }}"}
	}
	p := mustExpand(t, `on: push
jobs:
  docs:
    runs-on: linux/arm64
    cache: false
    env:
      TEMPLATE: ${{ vars.EXAMPLE }}
    steps:
      - run: echo docs
`, pc)
	j := planJob(t, p, "docs")
	if j.Spec.Env["TEMPLATE"] != "${{ secrets.EXAMPLE }}" {
		t.Fatalf("变量值没有原样保留：%q", j.Spec.Env["TEMPLATE"])
	}
	if len(j.Spec.Secrets) != 0 || j.SkipReason != "" {
		t.Errorf("带空格的普通变量文本被当成 secret：secrets=%v skip=%q", j.Spec.Secrets, j.SkipReason)
	}
}

func TestExpandJobVariantTracksActualReads(t *testing.T) {
	pc := ctx()
	pc.GitHub["event_name"] = EventWorkflowDispatch
	pc.Inputs = map[string]string{"enabled": "false"}
	pc.Vars = func(string) map[string]string {
		return map[string]string{"OPTIONAL": "opt", "MODE": "yes", "MAC_ONLY": "m"}
	}
	w := mustParse(t, `on:
  workflow_dispatch:
    inputs:
      enabled:
        type: boolean
        default: false
env:
  OVERRIDDEN: ${{ vars.FROM_WF }}
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    strategy:
      matrix:
        os: [linux, darwin]
    env:
      OVERRIDDEN: local
      OPT: ${{ vars[format('OPTIONAL')] || 'stable' }}
      TERNARY: ${{ vars.MODE == 'yes' && secrets.PROD || vars.EXAMPLE }}
      MAC: ${{ matrix.os == 'darwin' && vars.MAC_ONLY || '' }}
    steps:
      - run: echo ok
      - if: inputs.enabled
        run: echo skipped
        env:
          EXTRA: ${{ vars.EXTRA }}
`)
	plan, pj, usage := ExpandJobVariant(w, pc, "check", "check{os=linux}")
	if plan.Diags.HasErrors() || pj == nil {
		t.Fatalf("ExpandJobVariant 失败：pj=%v diags=%v", pj, plan.Diags)
	}
	if usage.All {
		t.Fatalf("已知下标和短路不应触发 All：%+v", usage)
	}
	for _, want := range []string{"OPTIONAL", "MODE"} {
		if !usage.Uses(want) {
			t.Errorf("缺少实际读取的变量 %s：%+v", want, usage)
		}
	}
	for _, notUsed := range []string{"FROM_WF", "EXAMPLE", "MAC_ONLY", "EXTRA"} {
		if usage.Uses(notUsed) {
			t.Errorf("不应记录未读取的变量 %s：%+v", notUsed, usage)
		}
	}
	if !usage.Chooses("MODE") {
		t.Errorf("选择 secret 的变量 MODE 应记入 ChoosesSecrets：%+v", usage)
	}
	if usage.Chooses("OPTIONAL") {
		t.Errorf("不选择 secret 的变量 OPTIONAL 不应记入 ChoosesSecrets：%+v", usage)
	}
	g := GuaranteedSecrets(w, pc, "check", pj.Matrix)
	if len(g) != 0 {
		t.Errorf("依赖变量条件的 secret 不应算作无条件引用：%v", g)
	}
}

func TestGuaranteedSecretsDirectAndShortCircuit(t *testing.T) {
	pc := ctx()
	w := mustParse(t, `on: push
jobs:
  check:
    runs-on: linux/arm64
    env:
      DIRECT: ${{ secrets.DIRECT }}
      SHORT: ${{ secrets.SHORT || vars.FALLBACK }}
      DYNAMIC: ${{ vars.FLAG == 'yes' && secrets.DYNAMIC || vars.OTHER }}
      LITERAL: ${{ vars.EXAMPLE }}
    steps:
      - if: github.ref == 'refs/heads/main'
        run: echo taken
        env:
          STEP_OK: ${{ secrets.STEP_OK }}
      - if: vars.RUN_STEP == 'yes'
        run: echo maybe
        env:
          STEP_VAR: ${{ secrets.STEP_VAR }}
`)
	got := GuaranteedSecrets(w, pc, "check", nil)
	want := []string{"DIRECT", "SHORT", "STEP_OK"}
	if !slices.Equal(got, want) {
		t.Fatalf("GuaranteedSecrets = %v，期望 %v", got, want)
	}
}

func TestExpandJobVariantReleaseFetchMatrixAndOverriddenEnvDiag(t *testing.T) {
	t.Run("release_fetch_matrix", func(t *testing.T) {
		pc := ctx()
		pc.Vars = func(string) map[string]string { return map[string]string{"REL_OS": "linux"} }
		w := mustParse(t, `on:
  push:
    tags: ["v*"]
jobs:
  build:
    runs-on: linux/arm64
    strategy:
      matrix:
        os: [linux, darwin]
    steps:
      - run: echo build
    outputs:
      bin: dist/
  publish:
    needs: [build]
    fetch:
      - from: build.bin
        to: out
        matrix:
          os: ${{ vars.REL_OS }}
    release:
      assets:
        - from: build.bin
          name: app
      uploads:
        - name: site
          url: https://example.com/api/releases
          token: ${{ secrets.SITE }}
`)
		plan, pj, usage := ExpandJobVariant(w, pc, "publish", "publish")
		if plan.Diags.HasErrors() || pj == nil {
			t.Fatalf("ExpandJobVariant 失败：pj=%v diags=%v", pj, plan.Diags)
		}
		if !usage.Uses("REL_OS") || !usage.Chooses("REL_OS") {
			t.Fatalf("release fetch.matrix 未记录 REL_OS：%+v", usage)
		}
	})

	t.Run("overridden_workflow_env_diag", func(t *testing.T) {
		pc := ctx()
		w := mustParse(t, `on: push
env:
  BAD: ${{ github.nonexistent }}
jobs:
  check:
    runs-on: linux/arm64
    env:
      BAD: local
    steps:
      - run: echo hi
`)
		full := Expand(w, pc)
		variant, _, usage := ExpandJobVariant(w, pc, "check", "check")
		if !full.Diags.HasErrors() {
			t.Fatal("Expand 应报告无效表达式")
		}
		if !variant.Diags.HasErrors() {
			t.Fatalf("ExpandJobVariant 应报告被覆盖 workflow env 中的无效表达式，diags=%v", variant.Diags)
		}
		if !usage.All {
			t.Fatalf("展开出错时应保守标记 All=true：%+v", usage)
		}
	})
}
