package workflow

import (
	"strings"
	"testing"
)

func TestExpandWarnsOnSchedule(t *testing.T) {
	t.Parallel()
	src := "name: sched\non:\n  schedule:\n    - cron: '0 1 * * *'\njobs:\n  build:\n    runs-on: linux/amd64\n    steps:\n      - run: echo ok\n"
	wf, diags := Parse("sched.yml", []byte(src))
	if diags.HasErrors() {
		t.Fatalf("Parse 应继续接受 on.schedule：%v", diags.Errors())
	}
	plan := Expand(wf, PlanContext{GitHub: map[string]any{"event_name": EventPush}})
	if plan.Diags.HasErrors() {
		t.Fatalf("Expand 不应因 on.schedule 报错：%v", plan.Diags.Errors())
	}
	warns := plan.Diags.Warnings()
	if len(warns) == 0 || !strings.Contains(warns.Error(), "on.schedule") {
		t.Fatalf("Expand 应对 on.schedule 输出警告，实际 %v", warns)
	}

	plain, diags := Parse("plain.yml", []byte("name: plain\non: push\njobs:\n  build:\n    runs-on: linux/amd64\n    steps:\n      - run: echo ok\n"))
	if diags.HasErrors() {
		t.Fatal(diags.Errors())
	}
	if w := Expand(plain, PlanContext{GitHub: map[string]any{"event_name": EventPush}}).Diags.Warnings(); len(w) != 0 {
		t.Fatalf("无 schedule 的 workflow 不应警告：%v", w)
	}
}
