package expr

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

// 嵌套 format 每层把结果翻倍：修复前 30 层会分配 GB 级内存，现在在构造过程中就以上限错误失败。
func TestFormatResultLimit(t *testing.T) {
	t.Parallel()
	const depth = 30
	src := strings.Repeat("format('{0}{0}', ", depth) + "'x'" + strings.Repeat(")", depth)
	_, err := EvalString(src, Context{})
	if err == nil {
		t.Fatal("嵌套 format 超过上限应报错")
	}
	if _, ok := errors.AsType[*Error](err); !ok {
		t.Fatalf("期望 *Error，实际 %T：%v", err, err)
	}
	if !strings.Contains(err.Error(), "字节上限") {
		t.Errorf("错误信息 = %q", err)
	}

	// 低于上限的结果仍然正常
	ok := strings.Repeat("format('{0}{0}', ", 5) + "'ab'" + strings.Repeat(")", 5)
	v, err := EvalString(ok, Context{})
	if err != nil {
		t.Fatalf("低于上限：%v", err)
	}
	if len(ToString(v)) != 2<<5 {
		t.Errorf("结果长度 = %d，期望 %d", len(ToString(v)), 2<<5)
	}
}

func TestJoinResultLimit(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("a", maxResultBytes/2+1)
	_, err := EvalString("join(x)", Context{"x": []any{big, big}})
	if err == nil || !strings.Contains(err.Error(), "字节上限") {
		t.Fatalf("join 超过上限：err = %v", err)
	}
	if _, err := EvalString("join(x)", Context{"x": []any{"a", "b"}}); err != nil {
		t.Fatalf("小数组：%v", err)
	}
}

func TestToJSONResultLimit(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("a", maxResultBytes+1)
	if _, err := EvalString("toJSON(x)", Context{"x": big}); err == nil || !strings.Contains(err.Error(), "字节上限") {
		t.Fatalf("toJSON 超过上限：err = %v", err)
	}
}

func TestInterpolateResultLimit(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("a", maxResultBytes)
	_, err := Interpolate("${{ x }}${{ x }}", Context{"x": big})
	if err == nil {
		t.Fatal("插值超过上限应报错")
	}
	if _, ok := errors.AsType[*Error](err); !ok {
		t.Fatalf("期望 *Error，实际 %T", err)
	}
	if !strings.Contains(err.Error(), "字节上限") {
		t.Errorf("错误信息 = %q", err)
	}
}

// Lenient.JSON 与 Strict.JSON 一样递归 normalize：嵌套的 Object 会被展开，而不是序列化成 {}。
func TestLenientJSONNormalizesNestedObject(t *testing.T) {
	t.Parallel()
	l := Lenient{"A": Strict{Name: "inner", Fields: map[string]any{"B": 1.0}}}
	v, err := EvalString("toJSON(vars)", Context{"vars": l})
	if err != nil {
		t.Fatal(err)
	}
	if want := "{\n  \"A\": {\n    \"B\": 1\n  }\n}"; v != want {
		t.Errorf("toJSON(vars) = %q，期望 %q", v, want)
	}
}

func TestErrorTruncatesLongExpr(t *testing.T) {
	t.Parallel()
	pad := strings.Repeat("a", 20_000)
	big := strings.Repeat("x", maxResultBytes)
	cases := []struct {
		name string
		run  func() error
	}{
		{"词法错误", func() error { _, err := Parse("'" + pad + "' @"); return err }},
		{"语法错误", func() error { _, err := Parse("'" + pad + "' =="); return err }},
		{"末尾多余内容", func() error { _, err := Parse("'" + pad + "' 1"); return err }},
		{"嵌套超限", func() error {
			_, err := Parse(strings.Repeat("(", 200) + "'" + pad[:1000] + "'" + strings.Repeat(")", 200))
			return err
		}},
		{"求值错误", func() error { _, err := EvalString("'"+pad+"' == github.event", testCtx()); return err }},
		{"插值缺少结束符", func() error { _, err := Interpolate("${{ '"+pad, testCtx()); return err }},
		{"插值结果超限", func() error { _, err := Interpolate(pad+"${{ x }}${{ x }}", Context{"x": big}); return err }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			err := c.run()
			if err == nil {
				t.Fatal("期望报错")
			}
			e, ok := errors.AsType[*Error](err)
			if !ok {
				t.Fatalf("期望 *Error，实际 %T：%v", err, err)
			}
			if n := utf8.RuneCountInString(e.Expr); n > 200 {
				t.Errorf("Error.Expr 长度 %d 字符超过 200", n)
			}
			if !strings.HasSuffix(e.Expr, "…") {
				t.Errorf("超长 Error.Expr 应带省略号：%q", e.Expr)
			}
			if len(err.Error()) > 200 {
				t.Errorf("错误信息长度 %d 超过 200 字节：%q", len(err.Error()), err.Error())
			}
		})
	}
}
