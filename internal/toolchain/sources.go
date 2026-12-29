package toolchain

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/redact"
)

const (
	SourceOfficial = "official"

	OfficialGoSource      = "https://go.dev/dl"
	OfficialNodeSource    = "https://nodejs.org/dist"
	OfficialNPMSource     = "https://registry.npmjs.org"
	OfficialBunSource     = "https://github.com/oven-sh/bun/releases/download"
	OfficialCMakeSource   = "https://github.com/Kitware/CMake/releases/download"
	OfficialNinjaSource   = "https://github.com/ninja-build/ninja/releases/download"
	OfficialSccacheSource = "https://github.com/mozilla/sccache/releases/download"

	StageIndex    = "获取版本索引"
	StageMetadata = "获取版本元数据"
	StageChecksum = "获取校验清单"
	StageDownload = "下载发行包"
	StageVerify   = "校验摘要"
	StageExtract  = "解包"

	maxRedirects = 10
)

// Sources 配置本机准备内置 runtime 时的下载源。单项优先于 Default；单项写 "official" 时忽略 Default 切回官方源。
type Sources struct {
	Default            string `toml:"default,omitempty"`
	Go                 string `toml:"go,omitempty"`
	Node               string `toml:"node,omitempty"`
	Pnpm               string `toml:"pnpm,omitempty"`
	Bun                string `toml:"bun,omitempty"`
	CMake              string `toml:"cmake,omitempty"`
	Ninja              string `toml:"ninja,omitempty"`
	Sccache            string `toml:"sccache,omitempty"`
	FallbackToOfficial bool   `toml:"fallback_to_official,omitempty"`
}

// ResolvedSource 是某个工具解析后的生效下载源。
type ResolvedSource struct {
	BaseURL    string
	Redacted   string
	IsOfficial bool
}

// FallbackNotice 记录镜像或代理不可用时回退官方源的原因。
type FallbackNotice struct {
	FromSource string
	Stage      string
	Reason     string
}

// InstallSummary 返回包含本地复用、实际下载源（脱敏后）及回退说明的任务日志文本。
func InstallSummary(reused bool, source string, fb *FallbackNotice, d time.Duration) string {
	if reused {
		return "已安装，直接使用"
	}
	dur := d.Round(time.Millisecond).String()
	if fb != nil {
		return fmt.Sprintf("源 %s %s失败（%s），已回退官方源 %s 下载并安装，用时 %s", fb.FromSource, fb.Stage, fb.Reason, source, dur)
	}
	if source != "" {
		return fmt.Sprintf("从 %s 下载并安装，用时 %s", source, dur)
	}
	return "下载并安装，用时 " + dur
}

// Normalize 返回去除首尾空白和 URL 末尾斜杠后的配置。
func (s Sources) Normalize() Sources {
	return Sources{
		Default:            normalizeSourceValue(s.Default),
		Go:                 normalizeSourceValue(s.Go),
		Node:               normalizeSourceValue(s.Node),
		Pnpm:               normalizeSourceValue(s.Pnpm),
		Bun:                normalizeSourceValue(s.Bun),
		CMake:              normalizeSourceValue(s.CMake),
		Ninja:              normalizeSourceValue(s.Ninja),
		Sccache:            normalizeSourceValue(s.Sccache),
		FallbackToOfficial: s.FallbackToOfficial,
	}
}

func normalizeSourceValue(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || v == SourceOfficial {
		return v
	}
	return strings.TrimRight(v, "/")
}

// Validate 检查默认源和各工具源的 URL 格式；错误信息不含原始凭据。
func (s Sources) Validate() error {
	n := s.Normalize()
	for _, item := range []struct {
		field string
		val   string
	}{
		{"default", n.Default},
		{"go", n.Go},
		{"node", n.Node},
		{"pnpm", n.Pnpm},
		{"bun", n.Bun},
		{"cmake", n.CMake},
		{"ninja", n.Ninja},
		{"sccache", n.Sccache},
	} {
		if item.val == "" || item.val == SourceOfficial {
			continue
		}
		if err := validateSourceURL(item.val); err != nil {
			return fmt.Errorf("[runtime_sources] 的 %s：%w", item.field, err)
		}
	}
	return nil
}

func validateSourceURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("不是合法的 URL")
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return fmt.Errorf("scheme 要是 https 或 http，不是 %q", u.Scheme)
	}
	if u.Hostname() == "" {
		return errors.New("缺少主机名")
	}
	if u.RawQuery != "" || u.Fragment != "" || strings.HasSuffix(raw, "?") || strings.HasSuffix(raw, "#") {
		return errors.New("不能带查询参数或 fragment")
	}
	return nil
}

// Secrets 返回源配置 URL 中需要脱敏的全部凭据。
func (s Sources) Secrets() []string {
	return redact.URLSecrets(s.Default, s.Go, s.Node, s.Pnpm, s.Bun, s.CMake, s.Ninja, s.Sccache)
}

// Resolve 返回内置工具 name 生效的下载源。
func (s Sources) Resolve(name string) ResolvedSource {
	n := s.Normalize()
	official := OfficialSourceURL(name)
	perTool := n.toolValue(name)
	if perTool == SourceOfficial {
		return ResolvedSource{BaseURL: official, Redacted: official, IsOfficial: true}
	}
	if perTool != "" {
		return ResolvedSource{
			BaseURL:    perTool,
			Redacted:   redact.URL(perTool),
			IsOfficial: perTool == official,
		}
	}
	if n.Default == "" || n.Default == SourceOfficial {
		return ResolvedSource{BaseURL: official, Redacted: official, IsOfficial: true}
	}
	proxied := n.Default + "/" + official
	return ResolvedSource{
		BaseURL:    proxied,
		Redacted:   redact.URL(proxied),
		IsOfficial: false,
	}
}

func (s Sources) toolValue(name string) string {
	switch name {
	case "go":
		return s.Go
	case "node":
		return s.Node
	case "pnpm":
		return s.Pnpm
	case "bun":
		return s.Bun
	case "cmake":
		return s.CMake
	case "ninja":
		return s.Ninja
	case "sccache":
		return s.Sccache
	default:
		return ""
	}
}

// OfficialSourceURL 返回内置工具 name 的官方下载源基地址。
func OfficialSourceURL(name string) string {
	switch name {
	case "go":
		return OfficialGoSource
	case "node":
		return OfficialNodeSource
	case "pnpm":
		return OfficialNPMSource
	case "bun":
		return OfficialBunSource
	case "cmake":
		return OfficialCMakeSource
	case "ninja":
		return OfficialNinjaSource
	case "sccache":
		return OfficialSccacheSource
	default:
		return ""
	}
}

// OfficialResolvedSource 返回内置工具 name 的官方 ResolvedSource。
func OfficialResolvedSource(name string) ResolvedSource {
	u := OfficialSourceURL(name)
	return ResolvedSource{BaseURL: u, Redacted: u, IsOfficial: true}
}

// Summary 返回脱敏后的配置摘要，供 doctor 和注册输出使用。
func (s Sources) Summary() string {
	n := s.Normalize()
	if (n.Default == "" || n.Default == SourceOfficial) &&
		n.Go == "" && n.Node == "" && n.Pnpm == "" && n.Bun == "" &&
		n.CMake == "" && n.Ninja == "" && n.Sccache == "" && !n.FallbackToOfficial {
		return "官方源（go、node、pnpm、bun、cmake、ninja、sccache）"
	}
	parts := make([]string, 0, 9)
	if n.Default == "" || n.Default == SourceOfficial {
		parts = append(parts, "默认官方源")
	} else {
		parts = append(parts, "默认代理="+redact.URL(n.Default))
	}
	for _, item := range []struct {
		name string
		val  string
	}{
		{"go", n.Go},
		{"node", n.Node},
		{"pnpm", n.Pnpm},
		{"bun", n.Bun},
		{"cmake", n.CMake},
		{"ninja", n.Ninja},
		{"sccache", n.Sccache},
	} {
		if item.val == "" {
			continue
		}
		if item.val == SourceOfficial {
			parts = append(parts, item.name+"=official")
		} else {
			parts = append(parts, item.name+"="+redact.URL(item.val))
		}
	}
	if n.FallbackToOfficial {
		parts = append(parts, "回退官方源=开启")
	} else {
		parts = append(parts, "回退官方源=关闭")
	}
	return strings.Join(parts, "，")
}

type redactedError struct {
	msg   string
	cause error
}

func (e *redactedError) Error() string { return e.msg }

func (e *redactedError) Unwrap() error { return e.cause }

type stageError struct {
	stage     string
	source    string
	retriable bool
	err       error
}

func (e *stageError) Error() string {
	return fmt.Sprintf("从 %s %s失败：%v", e.source, e.stage, e.err)
}

func (e *stageError) Unwrap() error { return e.err }

type sourceScope struct {
	resolved   ResolvedSource
	cleanBase  string
	authOrigin string
	authHeader string
	secrets    []string
	ins        *Installer
}

func (ins *Installer) scopeFor(resolved ResolvedSource) (*sourceScope, error) {
	clean, origin, auth, err := splitURLAuth(resolved.BaseURL)
	if err != nil {
		return nil, &stageError{
			stage:     StageMetadata,
			source:    resolved.Redacted,
			retriable: false,
			err:       errors.New("下载源地址无效"),
		}
	}
	secrets := []string{}
	addSecret := func(v string) {
		if v == "" || slices.Contains(secrets, v) {
			return
		}
		secrets = append(secrets, v)
		if len(v) >= redact.MinLen {
			b64 := base64.StdEncoding.EncodeToString([]byte(v))
			if !slices.Contains(secrets, b64) {
				secrets = append(secrets, b64)
			}
			rawB64 := base64.RawStdEncoding.EncodeToString([]byte(v))
			if !slices.Contains(secrets, rawB64) {
				secrets = append(secrets, rawB64)
			}
		}
	}
	for _, v := range ins.sources.Secrets() {
		addSecret(v)
	}
	for _, v := range redact.URLSecrets(resolved.BaseURL) {
		addSecret(v)
	}
	if tok, ok := strings.CutPrefix(auth, "Basic "); ok {
		addSecret(tok)
	}
	return &sourceScope{
		resolved:   resolved,
		cleanBase:  strings.TrimRight(clean, "/"),
		authOrigin: origin,
		authHeader: auth,
		secrets:    secrets,
		ins:        ins,
	}, nil
}

func splitURLAuth(raw string) (clean, origin, authHeader string, err error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" {
		return "", "", "", errors.New("不是合法的 HTTP(S) URL")
	}
	origin = urlOrigin(u)
	if u.User != nil {
		authHeader = basicAuth(u.User)
		u.User = nil
	}
	return u.String(), origin, authHeader, nil
}

func basicAuth(user *url.Userinfo) string {
	pw, _ := user.Password()
	raw := user.Username() + ":" + pw
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(raw))
}

func urlOrigin(u *url.URL) string {
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

func sameOrigin(a, b *url.URL) bool {
	return urlOrigin(a) == urlOrigin(b)
}

func (sc *sourceScope) sanitizeErr(err error) error {
	if err == nil {
		return nil
	}
	if len(sc.secrets) == 0 {
		return err
	}
	var cause error
	switch {
	case errors.Is(err, context.Canceled):
		cause = context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		cause = context.DeadlineExceeded
	}
	return &redactedError{
		msg:   redact.String(err.Error(), sc.secrets...),
		cause: cause,
	}
}

func (sc *sourceScope) fail(stage string, retriable bool, err error) error {
	return &stageError{
		stage:     stage,
		source:    sc.resolved.Redacted,
		retriable: retriable,
		err:       sc.sanitizeErr(err),
	}
}

func (sc *sourceScope) httpGet(ctx context.Context, rawURL string) (*http.Response, error) {
	cleanURL, targetOrigin, inlineAuth, err := splitURLAuth(rawURL)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cleanURL, nil)
	if err != nil {
		return nil, sc.sanitizeErr(err)
	}
	req.Header.Set("User-Agent", userAgent)
	switch {
	case inlineAuth != "":
		req.Header.Set("Authorization", inlineAuth)
	case sc.authHeader != "" && targetOrigin == sc.authOrigin:
		req.Header.Set("Authorization", sc.authHeader)
	}
	hc := sc.httpClient()
	resp, err := hc.Do(req)
	if err != nil {
		return nil, sc.sanitizeErr(err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("GET %s：%s", redact.URL(cleanURL), redact.String(resp.Status, sc.secrets...))
	}
	return resp, nil
}

func (sc *sourceScope) httpClient() *http.Client {
	base := sc.ins.baseHTTPClient()
	hc := *base
	prevRedirect := base.CheckRedirect
	hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 0 {
			if req.URL.Scheme != "https" {
				for _, v := range via {
					if v.URL.Scheme == "https" {
						return errors.New("拒绝从 https 重定向到 http")
					}
				}
			}
			if !sameOrigin(req.URL, via[0].URL) {
				req.Header.Del("Authorization")
			}
		}
		if prevRedirect != nil {
			return prevRedirect(req, via)
		}
		if len(via) >= maxRedirects {
			return fmt.Errorf("重定向超过 %d 次", maxRedirects)
		}
		return nil
	}
	return &hc
}

const maxJSONSize int64 = 32 << 20

func (sc *sourceScope) getJSON(ctx context.Context, rawURL string, v any) error {
	resp, err := sc.httpGet(ctx, rawURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONSize+1))
	if err != nil {
		return sc.sanitizeErr(err)
	}
	if int64(len(b)) > maxJSONSize {
		return fmt.Errorf("读取 %s：JSON 响应超过 %d MiB 上限", redact.URL(rawURL), maxJSONSize>>20)
	}
	if err := json.Unmarshal(b, v); err != nil {
		return sc.sanitizeErr(err)
	}
	return nil
}

func (sc *sourceScope) getText(ctx context.Context, rawURL string) (string, error) {
	resp, err := sc.httpGet(ctx, rawURL)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxTextSize+1))
	if err != nil {
		return "", sc.sanitizeErr(err)
	}
	if int64(len(b)) > maxTextSize {
		return "", fmt.Errorf("读取 %s：文本响应超过 %d MiB 上限", redact.URL(rawURL), maxTextSize>>20)
	}
	return string(b), nil
}
