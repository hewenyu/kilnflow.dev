package runner

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/actionkey"
	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
	"github.com/hewenyu/kilnflow.dev/internal/shorten"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

const maxSubmoduleDepth = 8

type submoduleCheckoutCtx struct {
	r         *Runner
	repoID    int64
	scope     gitScope
	tokens    gitTokens
	log       *runnerkit.LogShipper
	recursive bool
}

func newGitScopeForSource(src *runnerv1.Source, repos []string) gitScope {
	return newGitScope(&runnerv1.JobSpec{
		Source:       src,
		Repositories: repos,
	})
}

func (r *Runner) checkoutSubmodules(
	ctx context.Context,
	mirror string,
	src *runnerv1.Source,
	repos []string,
	allEntries, sel []actionkey.TreeEntry,
	tokens gitTokens,
	dest string,
	log *runnerkit.LogShipper,
) error {
	var subs []actionkey.TreeEntry
	for _, e := range sel {
		if e.Mode == actionkey.ModeSubmodule {
			subs = append(subs, e)
		}
	}
	if len(subs) == 0 {
		return nil
	}
	wsRoot, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer wsRoot.Close()

	sc := &submoduleCheckoutCtx{
		r:         r,
		repoID:    src.RepoId,
		scope:     newGitScopeForSource(src, repos),
		tokens:    tokens,
		log:       log,
		recursive: src.GetSubmodules() == workflow.SubmodulesRecursive,
	}
	ancestors := map[string]bool{
		strings.ToLower(src.CloneUrl) + "@" + src.Sha: true,
	}
	return sc.checkoutLevel(ctx, mirror, src.CloneUrl, allEntries, subs, wsRoot, 1, ancestors)
}

func (sc *submoduleCheckoutCtx) checkoutLevel(
	ctx context.Context,
	parentMirror, parentURL string,
	parentAll, targets []actionkey.TreeEntry,
	parentRoot *os.Root,
	depth int,
	ancestors map[string]bool,
) error {
	if len(targets) == 0 {
		return nil
	}
	if depth > maxSubmoduleDepth {
		return fmt.Errorf("子模块嵌套深度超过上限 %d 层", maxSubmoduleDepth)
	}
	gmData, err := readGitmodulesBlob(ctx, parentMirror, parentAll)
	if err != nil {
		return err
	}
	byPath, err := parseGitmodules(gmData)
	if err != nil {
		return err
	}
	for _, sub := range targets {
		rawURL, ok := byPath[sub.Path]
		if !ok {
			return fmt.Errorf("子模块 %s 在 .gitmodules 中没有对应的 path / url 声明", sub.Path)
		}
		if err := validateGitSHA(sub.SHA); err != nil {
			return fmt.Errorf("子模块 %s：%w", sub.Path, err)
		}
		resolvedURL, err := resolveSubmoduleURL(parentURL, rawURL, sc.scope)
		if err != nil {
			return fmt.Errorf("子模块 %s：%w", sub.Path, err)
		}
		ancKey := strings.ToLower(resolvedURL) + "@" + sub.SHA
		if ancestors[ancKey] {
			return fmt.Errorf("子模块 %s 存在循环引用（%s@%s）", sub.Path, safeSubmoduleURL(resolvedURL), shorten.Hash(sub.SHA))
		}
		subMirror, err := sc.fetchSubmodule(ctx, sub.Path, resolvedURL, sub.SHA)
		if err != nil {
			return err
		}
		out, err := git(ctx, subMirror, "", "ls-tree", "-r", "-z", "--full-tree", sub.SHA)
		if err != nil {
			return fmt.Errorf("列出子模块 %s 文件树：%w", sub.Path, err)
		}
		subAll := parseLsTree(out)
		subOSPath := filepath.FromSlash(sub.Path)
		if !filepath.IsLocal(subOSPath) {
			return fmt.Errorf("子模块路径越界：%s", sub.Path)
		}
		if err := parentRoot.MkdirAll(subOSPath, 0o755); err != nil {
			return fmt.Errorf("创建子模块目录 %s：%w", sub.Path, err)
		}
		subRoot, err := parentRoot.OpenRoot(subOSPath)
		if err != nil {
			return fmt.Errorf("打开子模块目录 %s：%w", sub.Path, err)
		}
		err = checkoutIntoRoot(ctx, subMirror, subAll, subRoot)
		if err == nil && sc.recursive {
			var nested []actionkey.TreeEntry
			for _, e := range subAll {
				if e.Mode == actionkey.ModeSubmodule {
					nested = append(nested, e)
				}
			}
			if len(nested) > 0 {
				ancestors[ancKey] = true
				err = sc.checkoutLevel(ctx, subMirror, resolvedURL, subAll, nested, subRoot, depth+1, ancestors)
				delete(ancestors, ancKey)
			}
		}
		_ = subRoot.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func (sc *submoduleCheckoutCtx) fetchSubmodule(ctx context.Context, subPath, resolvedURL, subSHA string) (string, error) {
	repo, _ := sc.scope.approve(resolvedURL)
	bucket := "pub"
	if repo != "" {
		bucket = "auth"
	}
	mirror := sc.r.cfg.cachePath(gitDirName, fmt.Sprintf("%d-sub-%s-%s.git", sc.repoID, bucket, shortURLHash(resolvedURL)))
	if err := ensureBareMirror(ctx, mirror); err != nil {
		return "", fmt.Errorf("准备子模块 %s 镜像：%w", subPath, err)
	}
	runnerkit.Touch(mirror)
	has, err := commitInMirror(ctx, mirror, subSHA)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("检查子模块 %s 本地镜像失败：%w", subPath, err)
	}
	if has {
		return mirror, nil
	}
	if repo != "" {
		sc.log.Printf("拉取子模块 %s（%s@%s）", subPath, repo, shorten.Hash(subSHA))
		if err := fetchSubmoduleAuth(ctx, mirror, repo, resolvedURL, subSHA, sc.tokens, sc.log); err != nil {
			return "", fmt.Errorf("拉取子模块 %s（%s）：%w", subPath, repo, err)
		}
		return mirror, nil
	}
	sc.log.Printf("拉取子模块 %s（%s@%s）", subPath, safeSubmoduleURL(resolvedURL), shorten.Hash(subSHA))
	if _, err := git(ctx, mirror, "", "fetch", "-q", "--no-tags", "--depth=1", "--", resolvedURL, subSHA); err != nil {
		if sameHostURL(resolvedURL, sc.scope) {
			if u, perr := url.Parse(resolvedURL); perr == nil {
				if dep := repoOfPath(u.Path); dep != "" {
					return "", fmt.Errorf("拉取子模块 %s（%s）失败（若是同一 installation 的私有仓库，请在 job 的 repositories 中声明 %s）：%w",
						subPath, safeSubmoduleURL(resolvedURL), dep, err)
				}
			}
		}
		return "", fmt.Errorf("拉取子模块 %s（%s）：%w", subPath, safeSubmoduleURL(resolvedURL), err)
	}
	return mirror, nil
}

func fetchSubmoduleAuth(ctx context.Context, mirror, repo, cloneURL, sha string, tokens gitTokens, log *runnerkit.LogShipper) error {
	op, l := newGitOpID(), gitOpLog{log: log}
	rctx := context.WithoutCancel(ctx)
	tok, exp, err := tokens.issueGitToken(ctx, op, repo)
	if err != nil {
		l.issueFailed(op, repo, err)
		if !gitOpSettled(err) {
			l.revoke(rctx, tokens, op, repo, "", time.Time{})
		}
		return fmt.Errorf("签发拉取子模块的 token：%w", err)
	}
	l.issued(op, repo, tok, exp)
	defer l.revoke(rctx, tokens, op, repo, tok, exp)
	_, err = git(ctx, mirror, tok, "fetch", "-q", "--no-tags", "--depth=1", "--", cloneURL, sha)
	return err
}

func readGitmodulesBlob(ctx context.Context, mirror string, entries []actionkey.TreeEntry) ([]byte, error) {
	for _, e := range entries {
		if e.Path != ".gitmodules" {
			continue
		}
		if e.Mode != actionkey.ModeFile && e.Mode != actionkey.ModeExecutable {
			return nil, errors.New(".gitmodules 必须是普通文件，不能是符号链接")
		}
		return git(ctx, mirror, "", "cat-file", "blob", e.SHA)
	}
	return nil, errors.New("仓库启用了 submodules，但提交中缺少 .gitmodules")
}

// parseGitmodules 按 Git 配置文件子集解析 .gitmodules，返回 path → url 映射，并拦截以 - 开头的参数注入。
func parseGitmodules(data []byte) (map[string]string, error) {
	type entry struct {
		path string
		url  string
	}
	entries := map[string]*entry{}
	var order []string
	var cur *entry
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			cur = nil
			end := strings.LastIndexByte(line, ']')
			if end <= 0 {
				continue
			}
			header := strings.TrimSpace(line[1:end])
			sec, rest, ok := strings.Cut(header, " ")
			if !ok || !strings.EqualFold(strings.TrimSpace(sec), "submodule") {
				continue
			}
			name, err := unquoteGitConfig(strings.TrimSpace(rest))
			if err != nil || name == "" {
				continue
			}
			if err := checkSubmoduleField("名称", name); err != nil {
				return nil, err
			}
			e := entries[name]
			if e == nil {
				e = &entry{}
				entries[name] = e
				order = append(order, name)
			}
			cur = e
			continue
		}
		if cur == nil {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(k))
		if key != "path" && key != "url" {
			continue
		}
		val, err := parseGitConfigValue(strings.TrimSpace(v))
		if err != nil {
			return nil, fmt.Errorf("解析 .gitmodules 的 %s：%w", key, err)
		}
		if key == "path" {
			cur.path = val
		} else {
			cur.url = val
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(order))
	for _, name := range order {
		e := entries[name]
		if e.path == "" || e.url == "" {
			continue
		}
		if err := checkSubmoduleField("path", e.path); err != nil {
			return nil, err
		}
		if err := checkSubmoduleField("url", e.url); err != nil {
			return nil, err
		}
		if strings.ContainsRune(e.path, '\\') {
			return nil, fmt.Errorf(".gitmodules 中子模块路径 %q 不能包含反斜杠", e.path)
		}
		clean := strings.TrimSuffix(path.Clean(e.path), "/")
		if clean != e.path || !filepath.IsLocal(filepath.FromSlash(clean)) {
			return nil, fmt.Errorf(".gitmodules 中子模块路径 %q 不合法", e.path)
		}
		out[clean] = e.url
	}
	return out, nil
}

func checkSubmoduleField(kind, val string) error {
	if val == "" || strings.HasPrefix(val, "-") || strings.ContainsAny(val, "\x00\r\n") {
		return fmt.Errorf(".gitmodules 中子模块%s %q 非法", kind, val)
	}
	return nil
}

func parseGitConfigValue(raw string) (string, error) {
	if strings.HasPrefix(raw, `"`) {
		return unquoteGitConfig(raw)
	}
	if i := strings.IndexAny(raw, "#;"); i >= 0 {
		raw = strings.TrimSpace(raw[:i])
	}
	return raw, nil
}

func unquoteGitConfig(raw string) (string, error) {
	if len(raw) < 2 || raw[0] != '"' {
		return "", fmt.Errorf("无效的引号字符串 %q", raw)
	}
	var b strings.Builder
	for i := 1; i < len(raw); i++ {
		c := raw[i]
		if c == '"' {
			rest := strings.TrimSpace(raw[i+1:])
			if rest != "" && !strings.HasPrefix(rest, "#") && !strings.HasPrefix(rest, ";") {
				return "", fmt.Errorf("引号后存在多余内容 %q", rest)
			}
			return b.String(), nil
		}
		if c == '\\' {
			if i+1 >= len(raw) {
				return "", errors.New("未闭合的转义符")
			}
			i++
			switch raw[i] {
			case '\\', '"':
				b.WriteByte(raw[i])
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			default:
				b.WriteByte(raw[i])
			}
			continue
		}
		b.WriteByte(c)
	}
	return "", errors.New("未闭合的双引号")
}

func isHTTPURL(raw string) bool {
	return strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "http://")
}

func resolveSubmoduleURL(parentURL, rawURL string, scope gitScope) (string, error) {
	rawURL = strings.TrimSpace(rawURL)
	if err := checkSubmoduleField("url", rawURL); err != nil {
		return "", err
	}
	if strings.HasPrefix(rawURL, "./") || strings.HasPrefix(rawURL, "../") {
		if isHTTPURL(parentURL) {
			return resolveRelativeHTTPURL(parentURL, rawURL)
		}
		parentDir := strings.TrimPrefix(parentURL, "file://")
		return filepath.Clean(filepath.Join(parentDir, filepath.FromSlash(rawURL))), nil
	}
	if !isHTTPURL(parentURL) {
		if strings.HasPrefix(rawURL, "ext::") || strings.HasPrefix(rawURL, "ssh://") || strings.HasPrefix(rawURL, "git://") {
			return "", fmt.Errorf("子模块地址 %s 使用了不支持的协议", safeSubmoduleURL(rawURL))
		}
		return rawURL, nil
	}
	if rewritten, matched, err := rewriteSameHostSSH(rawURL, scope); matched {
		if err != nil {
			return "", err
		}
		return rewritten, nil
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" {
		return "", fmt.Errorf("子模块地址 %s 必须是 https/http 或同主机相对地址", safeSubmoduleURL(rawURL))
	}
	if u.User != nil {
		return "", fmt.Errorf("子模块地址 %s 不能内嵌用户名或密码", safeSubmoduleURL(rawURL))
	}
	return u.String(), nil
}

func resolveRelativeHTTPURL(parentURL, rel string) (string, error) {
	u, err := url.Parse(parentURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", errors.New("无法解析父仓库地址")
	}
	basePath := strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), ".git")
	if basePath == "" || basePath == "/" {
		return "", errors.New("父仓库路径无效")
	}
	joined := path.Clean(basePath + "/" + rel)
	if !strings.HasPrefix(joined, "/") || strings.Count(strings.Trim(joined, "/"), "/") < 1 {
		return "", fmt.Errorf("相对子模块地址 %q 解析超出仓库层级", rel)
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	u.Path = joined
	return u.String(), nil
}

func rewriteSameHostSSH(raw string, scope gitScope) (rewritten string, matched bool, err error) {
	if scope.scheme == "" || scope.host == "" {
		return "", false, nil
	}
	var host, repoPath string
	switch {
	case strings.HasPrefix(raw, "ssh://"):
		u, perr := url.Parse(raw)
		if perr != nil {
			return "", true, errors.New("子模块 SSH 地址无法解析")
		}
		host, repoPath = u.Host, strings.TrimPrefix(u.Path, "/")
	case strings.Contains(raw, ":") && !strings.Contains(raw, "://"):
		left, right, ok := strings.Cut(raw, ":")
		if !ok {
			return "", false, nil
		}
		_, h, hasAt := strings.Cut(left, "@")
		if !hasAt || h == "" {
			return "", false, nil
		}
		host, repoPath = h, strings.TrimPrefix(right, "/")
	default:
		return "", false, nil
	}
	if !strings.EqualFold(host, scope.host) {
		return "", true, fmt.Errorf("子模块地址 %s 使用了异主机 SSH 协议，请改用 https 地址", safeSubmoduleURL(raw))
	}
	clean := path.Clean(repoPath)
	if clean == "." || strings.HasPrefix(clean, "..") || strings.Contains(clean, "?") || strings.Contains(clean, "#") || repoOfPath(clean) == "" {
		return "", true, fmt.Errorf("子模块 SSH 地址 %s 路径无效", safeSubmoduleURL(raw))
	}
	return scope.scheme + "://" + scope.host + "/" + clean, true, nil
}

func validateGitSHA(sha string) error {
	if len(sha) != 40 && len(sha) != 64 {
		return fmt.Errorf("无效的 commit sha %q", sha)
	}
	for i := range len(sha) {
		c := sha[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return fmt.Errorf("无效的 commit sha %q", sha)
		}
	}
	return nil
}

func shortURLHash(raw string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(raw)))
	return hex.EncodeToString(sum[:8])
}

func safeSubmoduleURL(raw string) string {
	if isHTTPURL(raw) {
		return safeGitURL(raw)
	}
	if strings.HasPrefix(raw, "./") || strings.HasPrefix(raw, "../") {
		return raw
	}
	return unparsableGitURL
}

func sameHostURL(raw string, scope gitScope) bool {
	u, err := url.Parse(raw)
	return err == nil && strings.EqualFold(u.Scheme, scope.scheme) && strings.EqualFold(u.Host, scope.host)
}
