package main

import (
	"bytes"
	"errors"
	"flag"
	"slices"
	"strings"
	"testing"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
)

func TestParse(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		args    []string
		wantPos []string
		wantF   bool
		wantS   string
		wantErr string
	}{
		{name: "没有参数", args: nil, wantPos: nil},
		{name: "只有位置参数", args: []string{"a", "b"}, wantPos: []string{"a", "b"}},
		{name: "flag 在前", args: []string{"-f", "--s", "x", "a"}, wantPos: []string{"a"}, wantF: true, wantS: "x"},
		{name: "flag 在中间和后面", args: []string{"a", "-s=x", "b", "-f"}, wantPos: []string{"a", "b"}, wantF: true, wantS: "x"},
		{name: "-- 之后全部是位置参数", args: []string{"a", "--", "-f", "--s", "x"}, wantPos: []string{"a", "-f", "--s", "x"}},
		{name: "-- 在最前", args: []string{"--", "-f"}, wantPos: []string{"-f"}},
		{name: "-- 之前的 flag 仍然生效", args: []string{"-f", "--", "-s"}, wantPos: []string{"-s"}, wantF: true},
		{name: "单独的 - 是位置参数", args: []string{"-", "-f"}, wantPos: []string{"-"}, wantF: true},
		{name: "未知 flag", args: []string{"a", "--nope"}, wantErr: "kiln t：flag provided but not defined: -nope"},
		{name: "flag 缺少值", args: []string{"a", "-s"}, wantErr: "flag needs an argument: -s"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			a := &app{stdout: &bytes.Buffer{}}
			fs := newFlags("t")
			f := fs.Bool("f", false, "")
			s := fs.String("s", "", "")
			pos, err := a.parse(fs, tt.args)
			if tt.wantErr != "" {
				if _, ok := errors.AsType[*usageError](err); !ok || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("parse() 错误 = %v，期望包含 %q 的用法错误", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(pos, tt.wantPos) || *f != tt.wantF || *s != tt.wantS {
				t.Errorf("parse() = %q, f = %v, s = %q；期望 %q, %v, %q", pos, *f, *s, tt.wantPos, tt.wantF, tt.wantS)
			}
		})
	}
}

// -h 输出参数说明到 stdout 并返回 flag.ErrHelp（退出码 0）。
func TestParseHelp(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	a := &app{stdout: &out}
	fs := newFlags("rerun")
	fs.String("mode", "failed", "failed | all")
	_, err := a.parse(fs, []string{"12", "-h"})
	if !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("parse(-h) 错误 = %v，期望 flag.ErrHelp", err)
	}
	for _, want := range []string{"kiln rerun 的参数：", "-mode", "failed | all"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("帮助输出 = %q，应包含 %q", out.String(), want)
		}
	}
}

func TestParseID(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in      string
		want    int64
		wantErr bool
	}{
		{in: "12", want: 12},
		{in: "#12", want: 12},
		{in: "0", want: 0},
		{in: "", wantErr: true},
		{in: "#", wantErr: true},
		{in: "##1", wantErr: true},
		{in: "1.5", wantErr: true},
		{in: "99999999999999999999", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()
			got, err := parseID(tt.in)
			if tt.wantErr {
				if _, ok := errors.AsType[*usageError](err); !ok {
					t.Errorf("parseID(%q) 错误 = %v，期望用法错误", tt.in, err)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("parseID(%q) = %d, %v；期望 %d", tt.in, got, err, tt.want)
			}
		})
	}
}

func TestInt32Flag(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in      string
		want    int32
		wantErr string
	}{
		{in: "7", want: 7},
		{in: "-1", want: -1},
		{in: "2147483647", want: 2147483647},
		{in: "-2147483648", want: -2147483648},
		{in: "2147483648", wantErr: "超出范围"},
		{in: "-2147483649", wantErr: "超出范围"},
		{in: "x", wantErr: "需要整数"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()
			fs := newFlags("t")
			n := int32Flag(fs, "n", 30, "")
			err := fs.Parse([]string{"-n", tt.in})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("-n %s 错误 = %v，应包含 %q", tt.in, err, tt.wantErr)
				}
				return
			}
			if err != nil || *n != tt.want {
				t.Errorf("-n %s = %d, %v；期望 %d", tt.in, *n, err, tt.want)
			}
		})
	}
}

func TestInt32FlagDefault(t *testing.T) {
	t.Parallel()
	fs := newFlags("t")
	n := int32Flag(fs, "n", 30, "")
	if err := fs.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if *n != 30 || fs.Lookup("n").DefValue != "30" {
		t.Errorf("默认值 = %d（DefValue %q），期望 30", *n, fs.Lookup("n").DefValue)
	}
}

func TestMultiFlag(t *testing.T) {
	t.Parallel()
	fs := newFlags("t")
	var m multi
	fs.Var(&m, "i", "")
	if err := fs.Parse([]string{"-i", "a=1", "-i", "b=2"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m, multi{"a=1", "b=2"}) || m.String() != "a=1,b=2" {
		t.Errorf("multi = %q（String %q），期望按顺序保留每个值", m, m.String())
	}
}

func TestSplitSub(t *testing.T) {
	t.Parallel()
	a := &app{}
	if sub, rest, err := a.splitSub(nil); err != nil || sub != "" || rest != nil {
		t.Errorf("splitSub(nil) = %q, %q, %v", sub, rest, err)
	}
	if sub, rest, err := a.splitSub([]string{"set", "A", "B"}); err != nil || sub != "set" || !slices.Equal(rest, []string{"A", "B"}) {
		t.Errorf("splitSub() = %q, %q, %v", sub, rest, err)
	}
	a = &app{}
	if sub, rest, err := a.splitSub([]string{"--json", "status", "extra"}); err != nil || !a.jsonOutput || sub != "status" || !slices.Equal(rest, []string{"extra"}) {
		t.Errorf("splitSub(--json) = %q, %q, json=%v, err=%v", sub, rest, a.jsonOutput, err)
	}
	a = &app{}
	if sub, rest, err := a.splitSub([]string{"--json"}); err != nil || !a.jsonOutput || sub != "" || rest != nil {
		t.Errorf("splitSub(仅 --json) = %q, %q, json=%v, err=%v", sub, rest, a.jsonOutput, err)
	}
}

func TestJSONFlagDoesNotSwallowFlagValue(t *testing.T) {
	t.Run("runs --workflow --json 不吞值型 flag 参数", func(t *testing.T) {
		cfg, f, _ := loggedIn(t)
		f.reply("ListRuns", &apiv1.ListRunsResponse{})
		got := runApp(t, cfg, "", "runs", "--workflow", "--json")
		if got.code != exitOK {
			t.Fatalf("code=%d stderr=%q stdout=%q", got.code, got.stderr, got.stdout)
		}
		reqs := f.requests("ListRuns")
		if len(reqs) != 1 {
			t.Fatalf("ListRuns 调用次数 = %d，期望 1", len(reqs))
		}
		reqMsg, ok := reqs[0].(*apiv1.ListRunsRequest)
		if !ok || reqMsg.Workflow != "--json" {
			t.Fatalf("ListRunsRequest = %+v，期望 Workflow == \"--json\"", reqMsg)
		}
		if strings.HasPrefix(strings.TrimSpace(got.stdout), "{") {
			t.Fatalf("未开启 --json 时不应输出 JSON：%q", got.stdout)
		}
	})

	t.Run("--json runs --workflow --json 两者并存", func(t *testing.T) {
		cfg, f, _ := loggedIn(t)
		f.reply("ListRuns", &apiv1.ListRunsResponse{})
		got := runApp(t, cfg, "", "--json", "runs", "--workflow", "--json")
		if got.code != exitOK {
			t.Fatalf("code=%d stderr=%q stdout=%q", got.code, got.stderr, got.stdout)
		}
		reqs := f.requests("ListRuns")
		if len(reqs) != 1 {
			t.Fatalf("ListRuns 调用次数 = %d，期望 1", len(reqs))
		}
		reqMsg, ok := reqs[0].(*apiv1.ListRunsRequest)
		if !ok || reqMsg.Workflow != "--json" {
			t.Fatalf("ListRunsRequest = %+v，期望 Workflow == \"--json\"", reqMsg)
		}
		if !strings.HasPrefix(strings.TrimSpace(got.stdout), "{") {
			t.Fatalf("前导 --json 应输出 JSON：%q", got.stdout)
		}
	})

	t.Run("var set --repo o/r -- FOO --json", func(t *testing.T) {
		cfg, f, _ := loggedIn(t)
		got := runApp(t, cfg, "", "var", "set", "--repo", "o/r", "--", "FOO", "--json")
		if got.code != exitOK {
			t.Fatalf("code=%d stderr=%q stdout=%q", got.code, got.stderr, got.stdout)
		}
		reqs := f.requests("SetVariable")
		if len(reqs) != 1 {
			t.Fatalf("SetVariable 调用次数 = %d，期望 1", len(reqs))
		}
		reqMsg, ok := reqs[0].(*apiv1.SetVariableRequest)
		if !ok || reqMsg.Name != "FOO" || reqMsg.Value != "--json" {
			t.Fatalf("SetVariableRequest = %+v，期望 Name=FOO Value=--json", reqMsg)
		}
		if strings.HasPrefix(strings.TrimSpace(got.stdout), "{") {
			t.Fatalf("-- 后的 --json 不应触发 JSON 输出：%q", got.stdout)
		}
	})

	t.Run("无 flag 叶子命令支持尾随 --json", func(t *testing.T) {
		cfg, f, _ := loggedIn(t)
		f.reply("GetAdminBinding", &apiv1.GetAdminBindingResponse{Bound: false, TokenLogin: true})

		ver := runApp(t, cfg, "", "version", "--json")
		if ver.code != exitOK || !strings.Contains(ver.stdout, `"version"`) {
			t.Fatalf("version --json 失败：code=%d out=%q err=%q", ver.code, ver.stdout, ver.stderr)
		}
		st := runApp(t, cfg, "", "admin", "status", "--json")
		if st.code != exitOK || !strings.Contains(st.stdout, `"token_login"`) {
			t.Fatalf("admin status --json 失败：code=%d out=%q err=%q", st.code, st.stdout, st.stderr)
		}
		tl := runApp(t, cfg, "", "admin", "token-login", "on", "--json")
		if tl.code != exitOK || !strings.Contains(tl.stdout, `"token_login": true`) {
			t.Fatalf("admin token-login on --json 失败：code=%d out=%q err=%q", tl.code, tl.stdout, tl.stderr)
		}
		ub := runApp(t, cfg, "", "admin", "unbind", "--json")
		if ub.code != exitOK || !strings.Contains(ub.stdout, `"bound": false`) {
			t.Fatalf("admin unbind --json 失败：code=%d out=%q err=%q", ub.code, ub.stdout, ub.stderr)
		}
	})
}

// 标准输入不是终端（测试中是 strings.Reader 或管道）时不当作终端处理。
func TestTerminalFd(t *testing.T) {
	t.Parallel()
	if _, ok := terminalFd(strings.NewReader("x")); ok {
		t.Error("strings.Reader 不应被当作终端")
	}
}
