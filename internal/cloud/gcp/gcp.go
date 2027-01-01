// Package gcp 实现基于 Google Compute Engine REST API 的弹性 Runner 云驱动。
package gcp

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/httpretry"
)

const (
	labelManagedBy      = "managed-by"
	labelManagedByValue = "kiln"
	labelCluster        = "kiln-cluster"
	labelProvider       = "kiln-provider"
	labelTemplate       = "kiln-template"
	labelDiskRole       = "kiln-disk-role"
	labelDiskRoleCache  = "cache"

	defaultHTTPTimeout    = 30 * time.Second
	defaultOpPollInterval = time.Second
	defaultOpWaitTimeout  = 60 * time.Second
	maxResponseBytes      = 16 << 20
)

type driverOptions struct {
	httpClient         *http.Client
	apiURL             string
	resourceManagerURL string
	oauthURL           string
	stsURL             string
	iamCredentialsURL  string
	oidcSigner         OIDCSigner
	now                func() time.Time
	opPollInterval     time.Duration
	opWaitTimeout      time.Duration
}

// Option 自定义 GCP Driver 的底层依赖。
type Option func(*driverOptions)

// WithHTTPClient 指定用于认证与 Compute Engine API 的 HTTP 客户端。
func WithHTTPClient(c *http.Client) Option {
	return func(o *driverOptions) { o.httpClient = c }
}

// WithAPIURL 覆盖 Compute Engine API 基础地址。
func WithAPIURL(rawURL string) Option {
	return func(o *driverOptions) { o.apiURL = strings.TrimRight(strings.TrimSpace(rawURL), "/") }
}

// WithResourceManagerURL 覆盖 Cloud Resource Manager API 基础地址（用于 testIamPermissions）。
func WithResourceManagerURL(rawURL string) Option {
	return func(o *driverOptions) { o.resourceManagerURL = strings.TrimRight(strings.TrimSpace(rawURL), "/") }
}

// WithTokenURL 覆盖 OAuth2 令牌交换地址。
func WithTokenURL(rawURL string) Option {
	return func(o *driverOptions) { o.oauthURL = strings.TrimSpace(rawURL) }
}

// WithSTSURL 覆盖 GCP STS 令牌交换地址。
func WithSTSURL(rawURL string) Option {
	return func(o *driverOptions) { o.stsURL = strings.TrimSpace(rawURL) }
}

// WithIAMCredentialsURL 覆盖 GCP IAM Credentials API 基础地址。
func WithIAMCredentialsURL(rawURL string) Option {
	return func(o *driverOptions) { o.iamCredentialsURL = strings.TrimRight(strings.TrimSpace(rawURL), "/") }
}

// WithOIDCSigner 注入用于 auth_mode="wif_oidc" 的短命 OIDC JWT 签发器。
func WithOIDCSigner(signer OIDCSigner) Option {
	return func(o *driverOptions) { o.oidcSigner = signer }
}

// WithNow 覆盖时钟函数。
func WithNow(fn func() time.Time) Option {
	return func(o *driverOptions) { o.now = fn }
}

// WithOpPollInterval 覆盖异步 Zone Operation 的轮询间隔。
func WithOpPollInterval(d time.Duration) Option {
	return func(o *driverOptions) { o.opPollInterval = d }
}

// WithOpWaitTimeout 覆盖异步 Zone Operation 的等待上限。
func WithOpWaitTimeout(d time.Duration) Option {
	return func(o *driverOptions) { o.opWaitTimeout = d }
}

type driver struct {
	opts driverOptions
}

// Driver 返回默认配置的 GCP 云驱动。
func Driver() cloud.Driver {
	return NewDriver()
}

// NewDriver 构造带可选覆盖项的 GCP 云驱动。
func NewDriver(opts ...Option) cloud.Driver {
	var o driverOptions
	for _, fn := range opts {
		if fn != nil {
			fn(&o)
		}
	}
	return &driver{opts: o}
}

var (
	_ cloud.Driver                    = (*driver)(nil)
	_ cloud.CacheDiskDriver           = (*driver)(nil)
	_ cloud.TemplateConfigNormalizer  = (*driver)(nil)
	_ cloud.ClusterTagNormalizer      = (*driver)(nil)
	_ cloud.CacheDiskDiagnosticDriver = (*driver)(nil)
)

func (d *driver) Kind() cloud.Kind { return cloud.KindGCP }

func (d *driver) ParseTemplateCacheConfig(cfgJSON []byte) cloud.TemplateCacheConfig {
	cfg := cloud.ParseTemplateCacheConfig(nil, cfgJSON)
	if cfg.DiskType == "" {
		cfg.DiskType = defaultDiskType
	}
	return cfg
}

func (d *driver) NormalizeTemplateConfig(cfgJSON []byte) ([]byte, error) {
	parsed, err := ParseTemplateConfig(cfgJSON)
	if err != nil {
		return nil, err
	}
	return json.Marshal(parsed)
}

func (d *driver) NormalizeClusterTag(tag string) string {
	return SanitizeLabel(cmp.Or(strings.TrimSpace(tag), cloud.DefaultClusterTag))
}

func (d *driver) EnforceCacheDiskDiagnostic(cfgJSON []byte, report *cloud.ConnectionReport) {
	enforceCacheDiskDiagnostic(cfgJSON, report)
}

func (d *driver) ValidateProviderConfig(cfgJSON, credsJSON []byte) (string, error) {
	cfg, err := ParseProviderConfig(cfgJSON)
	if err != nil {
		return "", err
	}
	return ProviderCredentialsHint(cfg, credsJSON)
}

func (d *driver) ValidateTemplateConfig(cfgJSON []byte) error {
	_, err := ParseTemplateConfig(cfgJSON)
	return err
}

func (d *driver) Open(cfgJSON, credsJSON []byte) (cloud.Provider, error) {
	cfg, err := ParseProviderConfig(cfgJSON)
	if err != nil {
		return nil, err
	}
	httpClient := d.opts.httpClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultHTTPTimeout}
	}
	nowFn := d.opts.now
	if nowFn == nil {
		nowFn = time.Now
	}
	apiURL := cmp.Or(d.opts.apiURL, cfg.APIURL, defaultAPIURL)
	if err := validateEndpointURL("api_url", apiURL); err != nil {
		return nil, err
	}
	crmURL := d.opts.resourceManagerURL
	if crmURL == "" {
		if apiURL != defaultAPIURL {
			crmURL = apiURL
		} else {
			crmURL = defaultResourceManagerURL
		}
	}
	if err := validateEndpointURL("resource_manager_url", crmURL); err != nil {
		return nil, err
	}

	var tokens accessTokenSource
	switch cfg.EffectiveAuthMode() {
	case AuthModeWIFOIDC:
		if len(bytes.TrimSpace(credsJSON)) > 0 {
			return nil, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "GCP WIF 无密钥模式不接受服务账号私钥 JSON"}
		}
		if d.opts.oidcSigner == nil {
			return nil, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "未配置 OIDC 签发器，无法启用 GCP WIF 认证"}
		}
		stsURL := cmp.Or(d.opts.stsURL, cfg.STSURL, defaultSTSURL)
		iamCredURL := cmp.Or(d.opts.iamCredentialsURL, cfg.IAMCredentialsURL, defaultIAMCredentialsURL)
		if err := validateEndpointURL("sts_url", stsURL); err != nil {
			return nil, err
		}
		if err := validateEndpointURL("iam_credentials_url", iamCredURL); err != nil {
			return nil, err
		}
		tokens = &wifTokenSource{
			signer:            d.opts.oidcSigner,
			audience:          cfg.WIFAudience,
			subject:           cfg.WIFSubject,
			impersonateSA:     cfg.ImpersonateServiceAccount,
			stsURL:            stsURL,
			iamCredentialsURL: iamCredURL,
			httpClient:        httpClient,
			now:               nowFn,
		}
	default:
		sa, err := parseServiceAccount(credsJSON)
		if err != nil {
			return nil, err
		}
		oauthURL := cmp.Or(d.opts.oauthURL, cfg.TokenURL, sa.TokenURI, defaultOAuthURL)
		if err := validateEndpointURL("token_url", oauthURL); err != nil {
			return nil, err
		}
		tokens = &tokenSource{
			sa:         sa,
			oauthURL:   oauthURL,
			httpClient: httpClient,
			now:        nowFn,
		}
	}

	pollInterval := d.opts.opPollInterval
	if pollInterval <= 0 {
		pollInterval = defaultOpPollInterval
	}
	waitTimeout := d.opts.opWaitTimeout
	if waitTimeout <= 0 {
		waitTimeout = defaultOpWaitTimeout
	}

	return &provider{
		cfg:            cfg,
		apiURL:         apiURL,
		crmURL:         crmURL,
		httpClient:     httpClient,
		tokens:         tokens,
		opPollInterval: pollInterval,
		opWaitTimeout:  waitTimeout,
	}, nil
}

type provider struct {
	cfg            ProviderConfig
	apiURL         string
	crmURL         string
	httpClient     *http.Client
	tokens         accessTokenSource
	opPollInterval time.Duration
	opWaitTimeout  time.Duration
}

var (
	_ cloud.Provider             = (*provider)(nil)
	_ cloud.CacheDiskProvider    = (*provider)(nil)
	_ cloud.ConnectionDiagnostic = (*provider)(nil)
)

func (p *provider) Kind() cloud.Kind { return cloud.KindGCP }

func (p *provider) TestConnection(ctx context.Context) error {
	endpoint := fmt.Sprintf("%s/compute/v1/projects/%s", p.apiURL, url.PathEscape(p.cfg.ProjectID))
	status, body, err := p.doJSON(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return classifyComputeError(status, body, "验证 GCP 项目连通性失败")
	}
	return nil
}

func (p *provider) doJSON(ctx context.Context, method, endpoint string, payload any) (int, []byte, error) {
	token, err := p.tokens.Token(ctx)
	if err != nil {
		return 0, nil, err
	}
	var bodyReader io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "序列化 GCP 请求失败", Err: err}
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return 0, nil, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "构造 GCP API 请求失败", Err: err}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return 0, nil, &cloud.CloudError{Kind: cloud.ErrTransient, Message: "调用 GCP Compute Engine API 失败", Err: err}
	}
	defer func() {
		httpretry.Discard(resp.Body)
		_ = resp.Body.Close()
	}()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return 0, nil, &cloud.CloudError{Kind: cloud.ErrTransient, Message: "读取 GCP API 响应失败", Err: err}
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		data = []byte(redactSecrets(string(data), token))
	}
	return resp.StatusCode, data, nil
}

func lastPathSegment(s string) string {
	s = strings.TrimRight(strings.TrimSpace(s), "/")
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		return s[idx+1:]
	}
	return s
}
