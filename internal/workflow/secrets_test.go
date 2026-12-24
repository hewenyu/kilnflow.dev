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
