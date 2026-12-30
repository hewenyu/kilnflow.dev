package web

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"
)

// 多语言的消息契约（text.go、docs/I18N.md）：服务端给出的消息必须在前端的两种语言的词典中都有、参数一致；
// 地址中的提示（?flash=）只接受登记的消息和合格的参数。

// localesDir 是前端词典所在的目录（相对本包）。
const (
	localesDir = "../../../web/src/i18n/locales"
	webSrcDir  = "../../../web/src"
)

var (
	tsMsgKeyLitRe    = regexp.MustCompile("['\"`]([a-zA-Z0-9_]+(?:\\.[a-zA-Z0-9_]+)+)['\"`]")
	tsEnumLabelPreRe = regexp.MustCompile(`enumLabel\([^,]+,\s*'([a-zA-Z0-9_]+)'`)
	tsTemplatePreRe  = regexp.MustCompile("`([a-zA-Z0-9_]+)\\.\\$\\{")
)

// testLocales 是前端支持的语言（web/src/i18n/locale-id.ts）。
var testLocales = []string{"zh-CN", "en"}

// loadDict 读取语言 locale 的词典：值是文案，或复数的各个形式（{"one": …, "other": …}）。
func loadDict(t *testing.T, locale string) map[string]json.RawMessage {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(localesDir, locale+".json"))
	if err != nil {
		t.Fatalf("读取词典 %s：%v", locale, err)
	}
	var d map[string]json.RawMessage
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatalf("解析词典 %s：%v", locale, err)
	}
	return d
}

// entryForms 返回词典中一条文案的全部写法（复数文案的每个形式）。
func entryForms(t *testing.T, raw json.RawMessage) []string {
	t.Helper()
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []string{s}
	}
	var forms map[string]string
	if err := json.Unmarshal(raw, &forms); err != nil || forms["other"] == "" {
		t.Fatalf("词典的值应为文案或带 other 的复数形式：%s", raw)
	}
	return slices.Collect(maps.Values(forms))
}

// placeholderRe 与前端 messages.ts 的占位符相同：{name}、{name, number}、{name, time}、{name, duration}。
var placeholderRe = regexp.MustCompile(`\{(\w+)(?:,\s*(number|time|duration))?\}`)

// entryParams 返回文案中的参数名和格式（复数的各个形式合在一起）。
func entryParams(t *testing.T, raw json.RawMessage) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, f := range entryForms(t, raw) {
		for _, m := range placeholderRe.FindAllStringSubmatch(f, -1) {
			out[m[1]] = m[2]
		}
	}
	return out
}

// textZH 按中文词典显示 uiText（与前端的规则相同：复数取 other，数字原样），测试据此检查页面上的中文。
func textZH(t *testing.T, x uiText) string {
	t.Helper()
	if x.id == "" {
		return x.raw
	}
	raw, ok := loadDict(t, "zh-CN")[string(x.id)]
	if !ok {
		t.Fatalf("中文词典中没有 %q", x.id)
	}
	forms := entryForms(t, raw)
	s := forms[0]
	return placeholderRe.ReplaceAllStringFunc(s, func(p string) string {
		m := placeholderRe.FindStringSubmatch(p)
		name := m[1]
		v, ok := x.params[name]
		if !ok {
			t.Errorf("%q 缺少参数 %q", x.id, name)
			return "…"
		}
		if m[2] == "duration" {
			// 时长（秒）：与前端相同，整分钟显示为分钟，其余显示为秒
			return zhDuration(time.Duration(toInt64(t, v)) * time.Second)
		}
		if f, ok := v.(float64); ok {
			// 从页面数据解码的数字是 float64：按整数显示，与前端相同
			return strconv.FormatFloat(f, 'f', -1, 64)
		}
		return fmt.Sprint(v)
	})
}

// zhDuration 按中文显示时长（与前端相同：整分钟显示为分钟，其余显示为秒）。
func zhDuration(d time.Duration) string {
	if d >= time.Minute && d%time.Minute == 0 {
		return fmt.Sprintf("%d 分钟", int(d/time.Minute))
	}
	return fmt.Sprintf("%d 秒", int(d.Round(time.Second)/time.Second))
}

// toInt64 返回整数参数的值（直接构造的是 int64，从页面数据解码的是 float64）。
func toInt64(t *testing.T, v any) int64 {
	t.Helper()
	switch n := v.(type) {
	case int64:
		return n
	case float64:
		return int64(n)
	case json.Number:
		i, err := n.Int64()
		if err == nil {
			return i
		}
	}
	t.Errorf("参数 %v 不是整数", v)
	return 0
}

// textsZH 按中文词典显示一组 uiText。
func textsZH(t *testing.T, xs []uiText) []string {
	t.Helper()
	out := make([]string, 0, len(xs))
	for _, x := range xs {
		out = append(out, textZH(t, x))
	}
	return out
}

// flashZH 按中文词典显示地址中的提示（经 parseFlash 校验，与页面上显示的相同）。
func flashZH(t *testing.T, v string) string {
	t.Helper()
	return textZH(t, parseFlash(v))
}

// bodyZH 返回页面 body 的数据（JSON），其中的消息按中文词典换成文字（与 textZH 相同），测试据此检查页面上的中文。
// 消息是只有 id 和 params 两个键的对象。
func bodyZH(t *testing.T, body string) string {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("页面数据不是 JSON：%v：%.300s", err, body)
	}
	var walk func(v any) any
	walk = func(v any) any {
		switch x := v.(type) {
		case map[string]any:
			if id, ok := x["id"].(string); ok && len(x) <= 2 {
				params, _ := x["params"].(map[string]any)
				if _, has := x["params"]; len(x) == 1 || params != nil || !has {
					return textZH(t, uiText{id: msgID(id), params: params})
				}
			}
			for k, e := range x {
				x[k] = walk(e)
			}
		case []any:
			for i, e := range x {
				x[i] = walk(e)
			}
		}
		return v
	}
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(walk(v)); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

// wantPageZH 检查页面 body 的名称、导航和中文标题。
func wantPageZH(t *testing.T, body, page, nav, title string) {
	t.Helper()
	if pg := parsePage(t, body); pg.Page != page || pg.Nav != nav || textZH(t, pg.Title) != title {
		t.Fatalf("页面 = %q，导航 = %q，标题 = %q；应为 %q、%q、%q", pg.Page, pg.Nav, textZH(t, pg.Title), page, nav, title)
	}
}

// pageTextZH 返回页面上显示的主要文字（中文）：错误页的标题和原因，登录页的说明和表单错误。
func pageTextZH(t *testing.T, body string) string {
	t.Helper()
	switch pg := parsePage(t, body); pg.Page {
	case "error":
		p := pageData[errorPage](t, body)
		return textZH(t, p.Heading) + "\n" + textZH(t, p.Reason)
	case "login":
		p := pageData[loginData](t, body)
		out := []string{textZH(t, p.Notice)}
		for _, e := range p.Form.Errors {
			out = append(out, textZH(t, e))
		}
		return strings.Join(out, "\n")
	default:
		t.Fatalf("不是错误页或登录页：%s", pg.Page)
		return ""
	}
}

// TestMessagesInDictionaries：服务端的每条消息在两种语言的词典中都有，参数名与登记的相同；
// 按数字、时间格式化的参数必须是整数。
func TestMessagesInDictionaries(t *testing.T) {
	for _, locale := range testLocales {
		dict := loadDict(t, locale)
		for id, spec := range messages {
			raw, ok := dict[string(id)]
			if !ok {
				t.Errorf("%s 词典中没有服务端的消息 %q", locale, id)
				continue
			}
			got := entryParams(t, raw)
			if !slices.Equal(slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(spec.params))) {
				t.Errorf("%s 词典中 %q 的参数 %v，服务端登记的是 %v", locale, id, slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(spec.params)))
			}
			for name, format := range got {
				if format != "" && spec.params[name] != paramInt {
					t.Errorf("%s 词典中 %q 的参数 %q 按 %s 格式化，服务端应登记为整数", locale, id, name, format)
				}
			}
		}
	}
}

func parsePackageGoFiles(t *testing.T) (*token.FileSet, []*ast.File) {
	t.Helper()
	fset := token.NewFileSet()
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	files := make([]*ast.File, 0, len(names))
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	return fset, files
}

func isMsgIDConstSpec(vs *ast.ValueSpec) bool {
	id, ok := vs.Type.(*ast.Ident)
	return ok && id.Name == "msgID"
}

func isMessagesRegistrySpec(vs *ast.ValueSpec) bool {
	return len(vs.Names) == 1 && vs.Names[0].Name == "messages"
}

func collectIdents(node ast.Node, used map[string]bool) {
	ast.Inspect(node, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			used[id.Name] = true
		}
		return true
	})
}

func isMessageSpecsFuncDecl(decl ast.Decl) bool {
	fn, ok := decl.(*ast.FuncDecl)
	return ok && fn.Recv == nil && strings.HasSuffix(fn.Name.Name, "MessageSpecs")
}

func usedIdentsOutsideMsgRegistry(files []*ast.File) map[string]bool {
	used := map[string]bool{}
	for _, f := range files {
		for _, decl := range f.Decls {
			if isMessageSpecsFuncDecl(decl) {
				continue
			}
			g, ok := decl.(*ast.GenDecl)
			if !ok {
				collectIdents(decl, used)
				continue
			}
			for _, spec := range g.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if ok && (isMsgIDConstSpec(vs) || isMessagesRegistrySpec(vs)) {
					continue
				}
				collectIdents(spec, used)
			}
		}
	}
	return used
}

func checkMsgIDSpec(t *testing.T, fset *token.FileSet, vs *ast.ValueSpec, used map[string]bool) int {
	t.Helper()
	if !isMsgIDConstSpec(vs) {
		return 0
	}
	n := 0
	for i, v := range vs.Values {
		lit, ok := v.(*ast.BasicLit)
		if !ok {
			t.Errorf("%s：msgID 常量应为字符串字面量", fset.Position(v.Pos()))
			continue
		}
		s, _ := strconv.Unquote(lit.Value)
		n++
		if _, ok := messages[msgID(s)]; !ok {
			t.Errorf("%s：消息 %q 没有登记在 messages 中", fset.Position(v.Pos()), s)
		}
		if i < len(vs.Names) && !used[vs.Names[i].Name] {
			t.Errorf("%s：msgID 常量 %s（%q）未在业务代码中使用", fset.Position(vs.Names[i].Pos()), vs.Names[i].Name, s)
		}
	}
	return n
}

// TestMsgIDsRegistered：包中声明的每个 msgID 常量都登记在 messages 中并在业务代码中使用（没有登记的消息不经过契约检查）。
func TestMsgIDsRegistered(t *testing.T) {
	fset, files := parsePackageGoFiles(t)
	used := usedIdentsOutsideMsgRegistry(files)
	n := 0
	for _, f := range files {
		for _, decl := range f.Decls {
			g, ok := decl.(*ast.GenDecl)
			if !ok || g.Tok != token.CONST {
				continue
			}
			for _, spec := range g.Specs {
				if vs, ok := spec.(*ast.ValueSpec); ok {
					n += checkMsgIDSpec(t, fset, vs, used)
				}
			}
		}
	}
	if n != len(messages) {
		t.Errorf("声明了 %d 个 msgID 常量，messages 中登记了 %d 条", n, len(messages))
	}
}

func TestMergeMessageSpecs(t *testing.T) {
	got := mergeMessageSpecs(
		map[msgID]msgSpec{"a.one": {flash: true}},
		map[msgID]msgSpec{"b.two": {params: map[string]paramKind{"name": paramString}}},
	)
	if len(got) != 2 || !got["a.one"].flash || got["b.two"].params["name"] != paramString {
		t.Fatalf("合并结果不符：%+v", got)
	}

	defer func() {
		if r := recover(); r == nil {
			t.Fatal("重复消息键应触发 panic")
		}
	}()
	mergeMessageSpecs(
		map[msgID]msgSpec{"dup.key": {}},
		map[msgID]msgSpec{"dup.key": {flash: true}},
	)
}

func TestUsedIdentsOutsideMsgRegistrySkipsMessageSpecsFuncs(t *testing.T) {
	const src = `package web

const (
	msgOnlyInCatalog msgID = "catalog.only"
	msgUsedInCode    msgID = "code.used"
)

func sampleMessageSpecs() map[msgID]msgSpec {
	return map[msgID]msgSpec{
		msgOnlyInCatalog: {},
		msgUsedInCode:    {},
	}
}

func caller() msgID { return msgUsedInCode }
`
	f, err := parser.ParseFile(token.NewFileSet(), "sample.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	used := usedIdentsOutsideMsgRegistry([]*ast.File{f})
	if used["msgOnlyInCatalog"] {
		t.Fatal("仅出现在 *MessageSpecs 中的 msgID 不应计为业务代码已使用")
	}
	if !used["msgUsedInCode"] {
		t.Fatal("业务代码引用的 msgID 应计为已使用")
	}
}

func TestArgConstsUsed(t *testing.T) {
	fset, files := parsePackageGoFiles(t)
	used := map[string]bool{}
	for _, f := range files {
		for _, decl := range f.Decls {
			g, ok := decl.(*ast.GenDecl)
			if !ok {
				collectIdents(decl, used)
				continue
			}
			for _, spec := range g.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if ok && len(vs.Names) == 1 && strings.HasPrefix(vs.Names[0].Name, "arg") && len(vs.Values) == 1 {
					if _, isLit := vs.Values[0].(*ast.BasicLit); isLit {
						continue
					}
				}
				collectIdents(spec, used)
			}
		}
	}
	for _, f := range files {
		for _, decl := range f.Decls {
			g, ok := decl.(*ast.GenDecl)
			if !ok || g.Tok != token.CONST {
				continue
			}
			for _, spec := range g.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for _, name := range vs.Names {
					if strings.HasPrefix(name.Name, "arg") && !used[name.Name] {
						t.Errorf("%s：未使用的 arg 常量 %s", fset.Position(name.Pos()), name.Name)
					}
				}
			}
		}
	}
}

func isFrontendSourceFile(name string) bool {
	if name == "testing.ts" {
		return false
	}
	if strings.HasSuffix(name, ".test.ts") || strings.HasSuffix(name, ".test.tsx") {
		return false
	}
	return strings.HasSuffix(name, ".ts") || strings.HasSuffix(name, ".tsx")
}

func collectFrontendMsgRefs(t *testing.T) (map[string]bool, []string) {
	t.Helper()
	exact := map[string]bool{}
	prefixSet := map[string]bool{}
	err := filepath.WalkDir(webSrcDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "test" {
				return filepath.SkipDir
			}
			return nil
		}
		if !isFrontendSourceFile(d.Name()) {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, m := range tsMsgKeyLitRe.FindAllSubmatch(b, -1) {
			if m[0][0] == m[0][len(m[0])-1] {
				exact[string(m[1])] = true
			}
		}
		for _, m := range tsEnumLabelPreRe.FindAllSubmatch(b, -1) {
			prefixSet[string(m[1])+"."] = true
		}
		for _, m := range tsTemplatePreRe.FindAllSubmatch(b, -1) {
			prefixSet[string(m[1])+"."] = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("扫描前端源码 %s：%v", webSrcDir, err)
	}
	return exact, slices.Sorted(maps.Keys(prefixSet))
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func TestDictionaryNoDeadKeys(t *testing.T) {
	exact, prefixes := collectFrontendMsgRefs(t)
	dict := loadDict(t, "zh-CN")
	for _, key := range slices.Sorted(maps.Keys(dict)) {
		if _, ok := messages[msgID(key)]; ok {
			continue
		}
		if exact[key] || hasAnyPrefix(key, prefixes) {
			continue
		}
		t.Errorf("词典键 %q 在前端和服务端均未引用", key)
	}
}

func TestUITextJSON(t *testing.T) {
	for _, c := range []struct {
		text uiText
		want string
	}{
		{uiText{}, `""`},
		{rawText("仓库 tester/demo"), `"仓库 tester/demo"`},
		{message(msgLoginNoticeLogout), `{"id":"login.noticeLogout"}`},
		{message(msgErrForbiddenReason, strArg(argLogin, "bob")), `{"id":"error.forbiddenReason","params":{"login":"bob"}}`},
		{message(msgErrOAuthExpReason, intArg(argCount, 10)), `{"id":"error.oauthExpiredReason","params":{"count":10}}`},
	} {
		b, err := json.Marshal(c.text)
		if err != nil || string(b) != c.want {
			t.Errorf("编码 %+v = %s（%v），应为 %s", c.text, b, err, c.want)
		}
		var back uiText
		if err := json.Unmarshal(b, &back); err != nil || back.id != c.text.id || back.raw != c.text.raw {
			t.Errorf("解码 %s = %+v（%v）", b, back, err)
		}
	}
}

func TestParseFlash(t *testing.T) {
	bound := func(login string) string {
		v, err := flashValue(message(msgAccountBound, strArg(argLogin, login)))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if got := flashZH(t, bound("octocat")); got != "已绑定 GitHub 账号 octocat，现在以 octocat 的身份登录。" {
		t.Errorf("绑定的提示 = %q", got)
	}
	if got := parseFlash(`{"id":"account.unbound"}`); got.id != msgAccountUnbound || got.params != nil {
		t.Errorf("没有参数的提示 = %+v", got)
	}
	// 不合格的消息不显示：不认识、不是 flash、参数多了少了或类型不对、过长、带控制字符、JSON 后面还有内容
	for _, v := range []string{
		`{"id":"nope.nope"}`,
		`{"id":"error.forbiddenReason","params":{"login":"bob"}}`,
		`{"id":"account.unbound","params":{"login":"x"}}`,
		`{"id":"account.bound"}`,
		`{"id":"account.bound","params":{"login":7}}`,
		`{"id":"account.bound","params":{"who":"x"}}`,
		`{"id":"account.bound","params":{"login":"` + strings.Repeat("长", maxFlashArgRunes+1) + `"}}`,
		`{"id":"account.bound","params":{"login":"a\nb"}}`,
		`{"id":"account.unbound"}{"id":"account.unbound"}`,
		`{"id":`,
		`{` + strings.Repeat(" ", maxFlashBytes) + `}`,
		"\xff\xfe",
		// 不是消息的任意文字（包括 JSON 字符串、数组、数字）都不显示：提示只能是登记过的消息
		"已请求取消",
		"ok",
		strings.Repeat("长", 300),
		`"已请求取消"`,
		`[{"id":"account.unbound"}]`,
		"42",
		` {"id":"account.unbound"}`,
	} {
		if got := parseFlash(v); !got.IsZero() {
			t.Errorf("parseFlash(%q) = %+v，应不显示", v, got)
		}
	}
	// 只有登记为 flash 的消息可以放进地址
	if _, err := flashValue(message(msgErrForbiddenReason, strArg(argLogin, "bob"))); err == nil {
		t.Error("不是 flash 的消息不应能放进地址")
	}
	if _, err := flashValue(message(msgAccountBound, strArg(argLogin, strings.Repeat("x", maxFlashArgRunes+1)))); err == nil {
		t.Error("过长的参数不应能放进地址")
	}
}

// TestFlashMessagesRoundTrip：每条登记为 flash 的消息带上合格的参数都能放进地址，经 parseFlash 原样取回；
// 少一个参数就不显示。
func TestFlashMessagesRoundTrip(t *testing.T) {
	n := 0
	for id, spec := range messages {
		if !spec.flash {
			continue
		}
		n++
		params := make(map[string]any, len(spec.params))
		for name, kind := range spec.params {
			if kind == paramInt {
				params[name] = int64(1800000000)
			} else {
				params[name] = "acme/kiln <b>&"
			}
		}
		text := uiText{id: id, params: params}
		if len(params) == 0 {
			text.params = nil
		}
		v, err := flashValue(text)
		if err != nil {
			t.Errorf("%q 不能放进地址：%v", id, err)
			continue
		}
		got := parseFlash(v)
		if got.id != id || !maps.Equal(got.params, text.params) {
			t.Errorf("%q 往返后 = %+v，应为 %+v", id, got, text)
		}
		for name := range spec.params {
			short := maps.Clone(params)
			delete(short, name)
			b, _ := json.Marshal(textJSON{ID: id, Params: short})
			if got := parseFlash(string(b)); !got.IsZero() {
				t.Errorf("%q 缺少参数 %q 时应不显示：%+v", id, name, got)
			}
		}
	}
	if n == 0 {
		t.Fatal("没有登记为 flash 的消息")
	}
}

// TestFlashInPage：页面数据中的提示是校验后的消息；不合格的提示不出现在页面数据中。
func TestFlashInPage(t *testing.T) {
	_, mux, _ := testDashboard(t, "")
	for _, c := range []struct {
		flash string
		want  string
	}{
		{`{"id":"account.unbound"}`, `{"id":"account.unbound"}`},
		{`{"id":"account.bound","params":{"login":"octocat"}}`, `{"id":"account.bound","params":{"login":"octocat"}}`},
		{`{"id":"error.csrfReason"}`, `""`},
		{"已保存", `""`},
		{"<b>已保存</b>", `""`},
	} {
		for _, browser := range []bool{false, true} {
			w := serve(mux, testReq{target: "/no/such/page?flash=" + url.QueryEscape(c.flash), browser: browser})
			b, _ := json.Marshal(parsePage(t, w.Body.String()).Flash)
			if got := string(b); got != c.want {
				t.Errorf("flash=%s（浏览器 %v）：页面数据中的 Flash = %s，应为 %s", c.flash, browser, got, c.want)
			}
		}
	}
}

func containsHan(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

func TestNoHardcodedChineseInRawTextAndMsgArgs(t *testing.T) {
	fset, files := parsePackageGoFiles(t)
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			id, ok := call.Fun.(*ast.Ident)
			if !ok || (id.Name != "rawText" && id.Name != "strArg") {
				return true
			}
			for _, arg := range call.Args {
				ast.Inspect(arg, func(inner ast.Node) bool {
					lit, ok := inner.(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						return true
					}
					if s, err := strconv.Unquote(lit.Value); err == nil && containsHan(s) {
						t.Errorf("%s：%s(...) 中禁止硬编码中文文案 %q，请改用登记的 msgID", fset.Position(lit.Pos()), id.Name, s)
					}
					return true
				})
			}
			return true
		})
	}
}
