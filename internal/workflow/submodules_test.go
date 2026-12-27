package workflow

import (
	"strings"
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/actionkey"
)

func TestParseAndExpandSubmodules(t *testing.T) {
	t.Parallel()
	src := `
name: cpp
on: [push]
jobs:
  a:
    runs-on: linux/amd64
    submodules: true
    steps: [{ run: cmake --version }]
  b:
    runs-on: linux/amd64
    submodules: recursive
    steps: [{ run: cmake --version }]
  c:
    runs-on: linux/amd64
    submodules: false
    steps: [{ run: cmake --version }]
`
	w, diags := Parse("ci.yml", []byte(src))
	if diags.HasErrors() {
		t.Fatalf("Parse 报错：%v", diags)
	}
	p := Expand(w, PlanContext{GitHub: map[string]any{"ref": "refs/heads/main"}})
	if p.Diags.HasErrors() {
		t.Fatalf("Expand 报错：%v", p.Diags)
	}
	got := map[string]string{}
	for _, j := range p.Jobs {
		got[j.JobID] = j.Spec.Submodules
	}
	if got["a"] != SubmodulesTrue || got["b"] != SubmodulesRecursive || got["c"] != "" {
		t.Fatalf("Submodules = %+v", got)
	}

	// 未开启 submodules 时 action key 与旧行为完全一致；开启后区分 true / recursive
	kNone, err := actionkey.Compute(actionkey.Input{Platform: "linux/amd64", Inputs: "abc"})
	if err != nil {
		t.Fatal(err)
	}
	kTrue, err := actionkey.Compute(actionkey.Input{Platform: "linux/amd64", Inputs: "abc", Submodules: SubmodulesTrue})
	if err != nil {
		t.Fatal(err)
	}
	kRec, err := actionkey.Compute(actionkey.Input{Platform: "linux/amd64", Inputs: "abc", Submodules: SubmodulesRecursive})
	if err != nil {
		t.Fatal(err)
	}
	if kNone == kTrue || kTrue == kRec || kNone == kRec {
		t.Fatalf("action key 未区分 submodules 模式：none=%s true=%s rec=%s", kNone, kTrue, kRec)
	}
}

func TestSubmodulesInputMatcherAndErrors(t *testing.T) {
	t.Parallel()
	m := NewInputMatcher([]string{"CMakeLists.txt", "src/", "third_party/fmt/"})
	if !m.Match("third_party/fmt") {
		t.Error("inputs 中的 third_party/fmt/ 应匹配子模块路径 third_party/fmt")
	}
	if empty := m.EmptyPatterns([]string{"CMakeLists.txt", "src/main.cc", "third_party/fmt"}); len(empty) != 0 {
		t.Errorf("不应误报空匹配：%v", empty)
	}

	cases := []struct {
		name, job, want string
	}{
		{
			name: "非法取值",
			job:  `{ runs-on: linux/amd64, submodules: shallow, steps: [{run: x}] }`,
			want: "只能是 false、true 或 recursive",
		},
		{
			name: "引用 secrets",
			job:  `{ runs-on: linux/amd64, submodules: "${{ secrets.X }}", steps: [{run: x}] }`,
			want: "不能引用 secrets",
		},
		{
			name: "发布 job 不允许写 submodules",
			job:  `{ submodules: true, release: { github: {} } }`,
			want: "submodules",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src := "name: x\non: [push]\njobs:\n  a: " + tc.job + "\n"
			w, diags := Parse("ci.yml", []byte(src))
			if !diags.HasErrors() {
				p := Expand(w, PlanContext{GitHub: map[string]any{"ref": "refs/heads/main"}})
				diags = p.Diags
			}
			if !diags.HasErrors() || !strings.Contains(diags.Error(), tc.want) {
				t.Fatalf("diags = %v，期望包含 %q", diags, tc.want)
			}
		})
	}
}
