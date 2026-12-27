package workflow

import (
	"strings"
	"testing"
)

func TestParseAndExpandMSVC(t *testing.T) {
	t.Parallel()
	src := `
name: cpp
on: [push]
jobs:
  build:
    strategy:
      matrix:
        include:
          - { os: linux, arch: amd64 }
          - { os: darwin, arch: arm64 }
          - { os: windows, arch: amd64 }
    runs-on: ${{ matrix.os }}/${{ matrix.arch }}
    msvc: ${{ matrix.os == 'windows' }}
    steps:
      - run: cmake --version
  win-custom:
    runs-on: windows/amd64
    msvc:
      arch: arm64
      sdk: 10.0.22621.0
      toolset: "14.42"
      spectre: true
    steps:
      - run: cl
`
	w, diags := Parse("ci.yml", []byte(src))
	if diags.HasErrors() {
		t.Fatalf("Parse 报错：%v", diags)
	}
	p := Expand(w, PlanContext{GitHub: map[string]any{"ref": "refs/heads/main"}})
	if p.Diags.HasErrors() {
		t.Fatalf("Expand 报错：%v", p.Diags)
	}
	byKey := map[string]*Spec{}
	for _, j := range p.Jobs {
		byKey[j.Key] = j.Spec
	}
	for _, j := range p.Jobs {
		switch j.JobID {
		case "build":
			if j.Spec.Platform == "windows/amd64" {
				if j.Spec.MSVC == nil || j.Spec.MSVC.Arch != "x64" {
					t.Errorf("windows 矩阵变体应启用 msvc x64，实际 %+v", j.Spec.MSVC)
				}
			} else if j.Spec.MSVC != nil {
				t.Errorf("非 Windows 矩阵变体 %s 不应启用 msvc：%+v", j.Spec.Platform, j.Spec.MSVC)
			}
		case "win-custom":
			want := MSVC{Arch: "arm64", SDK: "10.0.22621.0", Toolset: "14.42", Spectre: true}
			if j.Spec.MSVC == nil || *j.Spec.MSVC != want {
				t.Errorf("win-custom msvc = %+v，期望 %+v", j.Spec.MSVC, want)
			}
		}
	}
	_ = byKey
}

func TestMSVCErrors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, job, want string
	}{
		{
			name: "非 Windows 平台开启",
			job:  `{ runs-on: linux/amd64, msvc: true, steps: [{run: x}] }`,
			want: "Windows 宿主机",
		},
		{
			name: "与 container 同时使用",
			job:  `{ runs-on: linux/amd64, container: "debian@sha256:0000000000000000000000000000000000000000000000000000000000000000", msvc: true, steps: [{run: x}] }`,
			want: "不能与 container、vm 同时使用",
		},
		{
			name: "非法 arch",
			job:  `{ runs-on: windows/amd64, msvc: riscv64, steps: [{run: x}] }`,
			want: "msvc.arch",
		},
		{
			name: "非法 sdk 注入字符",
			job:  `{ runs-on: windows/amd64, msvc: { sdk: "10.0 & calc" }, steps: [{run: x}] }`,
			want: "msvc.sdk",
		},
		{
			name: "非法 toolset 注入字符",
			job:  `{ runs-on: windows/amd64, msvc: { toolset: "14.42;whoami" }, steps: [{run: x}] }`,
			want: "msvc.toolset",
		},
		{
			name: "引用 secrets",
			job:  `{ runs-on: windows/amd64, msvc: { sdk: "${{ secrets.X }}" }, steps: [{run: x}] }`,
			want: "不能引用 secrets",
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
