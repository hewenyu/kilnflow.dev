package expr

import (
	"slices"
	"strings"
)

// refs 返回表达式中以标识符开头的属性访问链，例如 "secrets.NPM_TOKEN"、"matrix.os"、"github"。
func refs(n Node) []string {
	var out []string
	var walk func(n Node)
	walk = func(n Node) {
		switch x := n.(type) {
		case ident, property, index:
			if c, ok := chain(x, walk); ok {
				out = append(out, c)
				return
			}
			switch y := x.(type) {
			case property:
				walk(y.target)
			case index:
				walk(y.target)
				walk(y.key)
			}
		case unary:
			walk(x.x)
		case binary:
			walk(x.l)
			walk(x.r)
		case call:
			for _, a := range x.args {
				walk(a)
			}
		}
	}
	walk(n)
	return out
}

// chain 把 a.b['c'].d 这样的访问链还原成 "a.b.c.d"。下标不是字符串字面量时，
// 先用 walk 分析下标表达式本身，再丢掉已收集的后缀（只保留下标之前的部分）。
func chain(n Node, walk func(Node)) (string, bool) {
	var parts []string
	for {
		switch x := n.(type) {
		case ident:
			parts = append(parts, x.name)
			slices.Reverse(parts)
			return strings.Join(parts, "."), true
		case property:
			parts = append(parts, x.name)
			n = x.target
		case index:
			if l, ok := x.key.(literal); ok {
				if s, ok := l.v.(string); ok {
					parts = append(parts, s)
					n = x.target
					continue
				}
			}
			walk(x.key)
			parts = parts[:0]
			n = x.target
		default:
			return "", false
		}
	}
}

// StringRefs 返回字符串中所有 ${{ }} 的引用。
func StringRefs(s string) ([]string, error) {
	return stringRefs(s, refs)
}

// StringRefsLive 返回求值时可能读到的引用。常量已经决定结果的 &&、|| 右侧不会求值，其中的引用不算。
func StringRefsLive(s string) ([]string, error) {
	return stringRefs(s, liveRefs)
}

func stringRefs(s string, collect func(Node) []string) ([]string, error) {
	if !HasExpr(s) {
		return nil, nil
	}
	segs, err := split(s)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, seg := range segs {
		if seg.Expr == "" {
			continue
		}
		n, err := Parse(seg.Expr)
		if err != nil {
			return nil, err
		}
		out = append(out, collect(n)...)
	}
	return out, nil
}

func liveRefs(n Node) []string {
	return analyzeLive(n).refs
}

// ConstantCondition 在条件不读取上下文时给出真假。条件会读到变量或其他上下文时 known 为假。
func ConstantCondition(src string) (value bool, known bool) {
	ok, err := EvalCondition(src, nil)
	if err != nil {
		return false, false
	}
	return ok, true
}

type liveInfo struct {
	refs  []string
	val   any
	known bool
}

func analyzeLive(n Node) liveInfo {
	switch x := n.(type) {
	case literal:
		return liveInfo{val: x.v, known: true}
	case ident, property, index:
		return analyzeAccess(x)
	case unary:
		info := analyzeLive(x.x)
		if info.known {
			info.val = !truthy(info.val)
		}
		return info
	case binary:
		return analyzeBinary(x)
	case call:
		var out []string
		for _, a := range x.args {
			out = append(out, analyzeLive(a).refs...)
		}
		return constantIfNoRefs(x, out)
	}
	return liveInfo{}
}

func analyzeAccess(n Node) liveInfo {
	var out []string
	walk := func(n Node) { out = append(out, analyzeLive(n).refs...) }
	if c, ok := chain(n, walk); ok {
		if c != "" {
			out = append(out, c)
		}
		return liveInfo{refs: out}
	}
	switch y := n.(type) {
	case property:
		return knownProperty(analyzeLive(y.target), y.name)
	case index:
		return knownIndex(analyzeLive(y.target), analyzeLive(y.key))
	}
	return liveInfo{}
}

func knownProperty(info liveInfo, name string) liveInfo {
	if !info.known {
		return info
	}
	v, err := getProp(info.val, name)
	if err != nil {
		info.known = false
		info.val = nil
		return info
	}
	info.val = v
	return info
}

func knownIndex(target, key liveInfo) liveInfo {
	info := liveInfo{refs: append(target.refs, key.refs...)}
	if target.known && key.known {
		if v, err := indexValue(target.val, key.val); err == nil {
			info.val, info.known = v, true
		}
	}
	return info
}

func analyzeBinary(x binary) liveInfo {
	left := analyzeLive(x.l)
	if x.op == opAnd || x.op == opOr {
		if left.known && ((x.op == opOr && truthy(left.val)) || (x.op == opAnd && !truthy(left.val))) {
			return left
		}
		right := analyzeLive(x.r)
		info := liveInfo{refs: append(left.refs, right.refs...)}
		if left.known && right.known {
			info.val, info.known = right.val, true
		}
		return info
	}
	right := analyzeLive(x.r)
	return constantIfNoRefs(x, append(left.refs, right.refs...))
}

func constantIfNoRefs(n Node, out []string) liveInfo {
	info := liveInfo{refs: out}
	if len(out) == 0 && len(refs(n)) == 0 {
		if v, err := eval(n, nil); err == nil {
			info.val, info.known = v, true
		}
	}
	return info
}
