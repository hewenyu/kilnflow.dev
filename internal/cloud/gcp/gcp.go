// Package gcp 实现基于 Google Compute Engine REST API 的弹性 Runner 云驱动。
package gcp

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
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
	opPollMaxMultiplier   = 5
	defaultOpWaitTimeout  = 60 * time.Second
	maxResponseBytes      = 16 << 20
)

var errOperationNotFound = errors.New("gcp zone operation not found")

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
	_ cloud.Driver          = (*driver)(nil)
	_ cloud.CacheDiskDriver = (*driver)(nil)
)

func (d *driver) Kind() cloud.Kind { return cloud.KindGCP }

func (d *driver) ParseTemplateCacheConfig(cfgJSON []byte) cloud.TemplateCacheConfig {
	cfg := cloud.ParseTemplateCacheConfig(nil, cfgJSON)
	if cfg.DiskType == "" {
		cfg.DiskType = defaultDiskType
	}
	return cfg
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

type insertInstanceRequest struct {
	Name              string                    `json:"name"`
	MachineType       string                    `json:"machineType"`
	Labels            map[string]string         `json:"labels"`
	Disks             []attachedDisk            `json:"disks"`
	NetworkInterfaces []networkInterface        `json:"networkInterfaces"`
	Metadata          *instanceMetadata         `json:"metadata,omitempty"`
	Tags              *networkTagsPayload       `json:"tags,omitempty"`
	ServiceAccounts   []instanceServiceAccount  `json:"serviceAccounts,omitempty"`
	Scheduling        *instanceSchedulingConfig `json:"scheduling,omitempty"`
}

type attachedDisk struct {
	Type             string                `json:"type,omitempty"`
	Boot             bool                  `json:"boot"`
	AutoDelete       bool                  `json:"autoDelete"`
	DeviceName       string                `json:"deviceName,omitempty"`
	Mode             string                `json:"mode,omitempty"`
	Source           string                `json:"source,omitempty"`
	InitializeParams *diskInitializeParams `json:"initializeParams,omitempty"`
}

type diskInitializeParams struct {
	DiskName    string            `json:"diskName,omitempty"`
	SourceImage string            `json:"sourceImage,omitempty"`
	DiskSizeGB  int64             `json:"diskSizeGb,omitempty"`
	DiskType    string            `json:"diskType,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
}

type resolvedCacheDisk struct {
	reuse       bool
	name        string
	zone        string
	providerRef string
	deviceName  string
	sizeGB      int64
	diskType    string
}

type networkInterface struct {
	Network       string         `json:"network"`
	Subnetwork    string         `json:"subnetwork,omitempty"`
	AccessConfigs []accessConfig `json:"accessConfigs,omitempty"`
}

type accessConfig struct {
	Type        string `json:"type"`
	Name        string `json:"name"`
	NetworkTier string `json:"networkTier,omitempty"`
}

type instanceMetadata struct {
	Items []metadataItem `json:"items"`
}

type metadataItem struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type networkTagsPayload struct {
	Items []string `json:"items"`
}

type instanceServiceAccount struct {
	Email  string   `json:"email"`
	Scopes []string `json:"scopes"`
}

type instanceSchedulingConfig struct {
	ProvisioningModel         string `json:"provisioningModel"`
	InstanceTerminationAction string `json:"instanceTerminationAction"`
	OnHostMaintenance         string `json:"onHostMaintenance"`
	AutomaticRestart          bool   `json:"automaticRestart"`
}

type zoneOperationResponse struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	TargetLink string `json:"targetLink"`
	SelfLink   string `json:"selfLink"`
	Error      *struct {
		Errors []struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
	} `json:"error"`
}

func (p *provider) CreateInstance(ctx context.Context, spec cloud.CreateSpec) (cloud.CreateResult, error) {
	if strings.TrimSpace(spec.Name) == "" {
		return cloud.CreateResult{}, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "实例名称不能为空"}
	}
	tpl, err := ParseTemplateConfig(spec.TemplateConfig)
	if err != nil {
		return cloud.CreateResult{}, err
	}
	cacheDisk, err := resolveCacheDisk(spec.CacheDisk, tpl)
	if err != nil {
		return cloud.CreateResult{}, err
	}
	zones, err := resolveCreateZones(spec, tpl, cacheDisk)
	if err != nil {
		return cloud.CreateResult{}, err
	}
	clusterTag := SanitizeLabel(cmp.Or(spec.ClusterTag, p.cfg.ClusterTag, defaultClusterTag))
	if clusterTag == "" {
		return cloud.CreateResult{}, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "cluster_tag 清理后为空"}
	}
	labels := map[string]string{
		labelManagedBy: labelManagedByValue,
		labelCluster:   clusterTag,
		labelProvider:  strconv.FormatInt(spec.ProviderID, 10),
		labelTemplate:  strconv.FormatInt(spec.TemplateID, 10),
	}
	metaKey, script := buildStartupScript(spec, tpl)

	var lastZoneErr error
	for _, zone := range zones {
		payload := p.buildInsertPayload(spec, tpl, zone, labels, metaKey, script, cacheDisk)
		endpoint := fmt.Sprintf("%s/compute/v1/projects/%s/zones/%s/instances",
			p.apiURL, url.PathEscape(p.cfg.ProjectID), url.PathEscape(zone))
		if spec.RequestID != "" {
			endpoint += "?requestId=" + url.QueryEscape(spec.RequestID)
		}

		status, body, err := p.doJSON(ctx, http.MethodPost, endpoint, payload)
		if err != nil {
			return cloud.CreateResult{}, err
		}
		if status < http.StatusOK || status >= http.StatusMultipleChoices {
			if shouldFallbackZone(status, body) {
				lastZoneErr = classifyComputeError(status, body, fmt.Sprintf("可用区 %s 创建实例失败", zone))
				continue
			}
			return cloud.CreateResult{}, classifyComputeError(status, body, fmt.Sprintf("可用区 %s 创建实例失败", zone))
		}
		op, err := parseZoneOperation(body, fmt.Sprintf("可用区 %s 创建实例", zone))
		if err != nil {
			return cloud.CreateResult{}, err
		}
		op, err = p.waitZoneOperation(ctx, zone, op, fmt.Sprintf("可用区 %s 创建实例", zone))
		if err != nil {
			return cloud.CreateResult{}, err
		}
		if fallback, opErr := classifyZoneOpError(zone, op, "创建实例"); opErr != nil {
			if fallback {
				lastZoneErr = opErr
				continue
			}
			return cloud.CreateResult{}, opErr
		}
		ref := cmp.Or(op.TargetLink, fmt.Sprintf("projects/%s/zones/%s/instances/%s", p.cfg.ProjectID, zone, spec.Name))
		return cloud.CreateResult{
			Zone:            zone,
			ProviderRef:     ref,
			DiskProviderRef: createdDiskProviderRef(p.cfg.ProjectID, zone, cacheDisk),
		}, nil
	}

	return cloud.CreateResult{}, &cloud.CloudError{
		Kind:    cloud.ErrStockout,
		Message: fmt.Sprintf("所有候选可用区（%s）均因容量或配额不足无法创建实例", strings.Join(zones, ",")),
		Err:     lastZoneErr,
	}
}

func createdDiskProviderRef(projectID, zone string, cacheDisk *resolvedCacheDisk) string {
	if cacheDisk == nil {
		return ""
	}
	if cacheDisk.reuse {
		return cacheDisk.providerRef
	}
	return fmt.Sprintf("projects/%s/zones/%s/disks/%s", projectID, zone, cacheDisk.name)
}

func resolveCacheDisk(d *cloud.CacheDiskAttachment, tpl TemplateConfig) (*resolvedCacheDisk, error) {
	if d == nil {
		return nil, nil
	}
	deviceName := cmp.Or(strings.TrimSpace(d.DeviceName), cloud.DefaultCacheDiskDeviceName)
	if !isValidDeviceName(deviceName) {
		return nil, &cloud.CloudError{
			Kind:    cloud.ErrInvalidConfig,
			Message: fmt.Sprintf("缓存数据盘 device_name 无效：%q", deviceName),
		}
	}
	zone := strings.TrimSpace(d.Zone)
	if zone != "" && strings.ContainsAny(zone, "/ \t\r\n") {
		return nil, &cloud.CloudError{
			Kind:    cloud.ErrInvalidConfig,
			Message: fmt.Sprintf("缓存数据盘可用区无效：%q", zone),
		}
	}
	name := strings.TrimSpace(d.Name)
	providerRef := strings.TrimSpace(d.ProviderRef)
	if providerRef != "" {
		if strings.ContainsAny(providerRef, " \t\r\n") {
			return nil, &cloud.CloudError{
				Kind:    cloud.ErrInvalidConfig,
				Message: fmt.Sprintf("缓存数据盘 provider_ref 无效：%q", providerRef),
			}
		}
		refZone, refName := parseDiskRef(providerRef)
		if zone != "" && refZone != "" && zone != refZone {
			return nil, &cloud.CloudError{
				Kind:    cloud.ErrInvalidConfig,
				Message: fmt.Sprintf("缓存数据盘 zone（%s）与 provider_ref 所属可用区（%s）不一致", zone, refZone),
			}
		}
		resolvedZone := cmp.Or(zone, refZone)
		if resolvedZone == "" {
			return nil, &cloud.CloudError{
				Kind:    cloud.ErrInvalidConfig,
				Message: "复用缓存数据盘需要提供有效的 zone 或 provider_ref",
			}
		}
		return &resolvedCacheDisk{
			reuse:       true,
			name:        cmp.Or(name, refName),
			zone:        resolvedZone,
			providerRef: providerRef,
			deviceName:  deviceName,
		}, nil
	}
	if name == "" || strings.ContainsAny(name, "/ \t\r\n") {
		return nil, &cloud.CloudError{
			Kind:    cloud.ErrInvalidConfig,
			Message: fmt.Sprintf("新建缓存数据盘缺少有效的 name：%q", d.Name),
		}
	}
	if d.SizeGB <= 0 {
		return nil, &cloud.CloudError{
			Kind:    cloud.ErrInvalidConfig,
			Message: "新建缓存数据盘的 size_gb 必须大于 0",
		}
	}
	diskType := cmp.Or(strings.TrimSpace(d.DiskType), tpl.EffectiveCacheDiskType())
	if strings.ContainsAny(diskType, " \t\r\n") {
		return nil, &cloud.CloudError{
			Kind:    cloud.ErrInvalidConfig,
			Message: fmt.Sprintf("新建缓存数据盘 disk_type 无效：%q", diskType),
		}
	}
	return &resolvedCacheDisk{
		reuse:      false,
		name:       name,
		zone:       zone,
		deviceName: deviceName,
		sizeGB:     d.SizeGB,
		diskType:   diskType,
	}, nil
}

func resolveCreateZones(spec cloud.CreateSpec, tpl TemplateConfig, cacheDisk *resolvedCacheDisk) ([]string, error) {
	if cacheDisk != nil && (cacheDisk.reuse || cacheDisk.zone != "") {
		return []string{cacheDisk.zone}, nil
	}
	if len(spec.CandidateZones) > 0 {
		return normalizeZones(spec.CandidateZones)
	}
	return tpl.Zones, nil
}

func isValidDeviceName(name string) bool {
	if name == "" || len(name) > maxGCPLabelLen {
		return false
	}
	for i := range len(name) {
		ch := name[i]
		isAlpha := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
		isDigit := ch >= '0' && ch <= '9'
		if !isAlpha && !isDigit && ch != '-' && ch != '_' {
			return false
		}
	}
	return true
}

func parseZoneOperation(body []byte, action string) (zoneOperationResponse, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return zoneOperationResponse{}, &cloud.CloudError{
			Kind:    cloud.ErrTransient,
			Message: action + "返回空操作响应",
		}
	}
	var op zoneOperationResponse
	if err := json.Unmarshal(body, &op); err != nil {
		return zoneOperationResponse{}, &cloud.CloudError{
			Kind:    cloud.ErrTransient,
			Message: action + "解析操作响应失败",
			Err:     err,
		}
	}
	return op, nil
}

func nextPollDelay(cur, maxDelay time.Duration) time.Duration {
	if cur <= 0 || cur >= maxDelay {
		return maxDelay
	}
	if cur > maxDelay/2 {
		return maxDelay
	}
	return cur * 2
}

func (p *provider) waitZoneOperation(ctx context.Context, zone string, op zoneOperationResponse, action string) (zoneOperationResponse, error) {
	if op.Status == "" || strings.EqualFold(op.Status, "DONE") {
		return op, nil
	}
	opName := strings.TrimSpace(op.Name)
	if opName == "" && op.SelfLink != "" {
		opName = lastPathSegment(op.SelfLink)
	}
	if opName == "" {
		return op, &cloud.CloudError{
			Kind:    cloud.ErrTransient,
			Message: fmt.Sprintf("%s返回未完成操作（status=%s）但缺少操作名", action, op.Status),
		}
	}

	waitCtx, cancel := context.WithTimeout(ctx, p.opWaitTimeout)
	defer cancel()

	opEndpoint := fmt.Sprintf("%s/compute/v1/projects/%s/zones/%s/operations/%s",
		p.apiURL, url.PathEscape(p.cfg.ProjectID), url.PathEscape(zone), url.PathEscape(opName))

	delay := p.opPollInterval
	maxDelay := p.opPollInterval * opPollMaxMultiplier

	for {
		if err := httpretry.Sleep(waitCtx, delay); err != nil {
			return op, &cloud.CloudError{
				Kind:    cloud.ErrTransient,
				Message: fmt.Sprintf("等待%s操作 %s 完成超时或被取消", action, opName),
				Err:     err,
			}
		}
		delay = nextPollDelay(delay, maxDelay)

		next, done, err := p.pollZoneOperationOnce(waitCtx, opEndpoint, opName, action)
		if err != nil {
			if waitCtx.Err() != nil {
				return op, &cloud.CloudError{
					Kind:    cloud.ErrTransient,
					Message: fmt.Sprintf("等待%s操作 %s 完成超时或被取消", action, opName),
					Err:     waitCtx.Err(),
				}
			}
			return op, err
		}
		if done {
			return next, nil
		}
		if next.Status != "" {
			op = next
		}
	}
}

func (p *provider) pollZoneOperationOnce(ctx context.Context, opEndpoint, opName, action string) (zoneOperationResponse, bool, error) {
	status, body, err := p.doJSON(ctx, http.MethodGet, opEndpoint, nil)
	if err != nil {
		if ctx.Err() == nil && cloud.IsKind(err, cloud.ErrTransient) {
			return zoneOperationResponse{}, false, nil
		}
		return zoneOperationResponse{}, false, err
	}
	if status == http.StatusNotFound {
		return zoneOperationResponse{}, false, &cloud.CloudError{
			Kind:    cloud.ErrTransient,
			Message: fmt.Sprintf("查询%s操作 %s 不存在（HTTP 404）", action, opName),
			Err:     errOperationNotFound,
		}
	}
	if httpretry.Retryable(status) {
		return zoneOperationResponse{}, false, nil
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return zoneOperationResponse{}, false, classifyComputeError(status, body, fmt.Sprintf("查询%s操作 %s 失败", action, opName))
	}
	next, err := parseZoneOperation(body, fmt.Sprintf("查询%s操作 %s", action, opName))
	if err != nil {
		return zoneOperationResponse{}, false, err
	}
	if next.Error != nil && len(next.Error.Errors) > 0 {
		return next, true, nil
	}
	if next.Status == "" {
		return zoneOperationResponse{}, false, &cloud.CloudError{
			Kind:    cloud.ErrTransient,
			Message: fmt.Sprintf("查询%s操作 %s 响应缺少 status 字段", action, opName),
		}
	}
	return next, strings.EqualFold(next.Status, "DONE"), nil
}

func classifyZoneOpError(zone string, op zoneOperationResponse, action string) (fallback bool, err error) {
	if op.Error == nil || len(op.Error.Errors) == 0 {
		return false, nil
	}
	first := op.Error.Errors[0]
	code := strings.ToUpper(strings.TrimSpace(first.Code))
	msg := strings.TrimSpace(first.Message)
	detail := cmp.Or(msg, code)

	if isZoneFallbackReason(code, msg) {
		kind := cloud.ErrStockout
		if strings.Contains(code, "QUOTA") || strings.Contains(strings.ToUpper(msg), "QUOTA_EXCEEDED") {
			kind = cloud.ErrQuota
		}
		return true, &cloud.CloudError{
			Kind:    kind,
			Message: fmt.Sprintf("可用区 %s %s失败：%s", zone, action, detail),
		}
	}
	switch {
	case isDiskInUseError([]string{code}, msg):
		return false, &cloud.CloudError{Kind: cloud.ErrDiskInUse, Message: fmt.Sprintf("可用区 %s %s失败（磁盘占用中）：%s", zone, action, detail)}
	case strings.Contains(code, "FORBIDDEN") || strings.Contains(code, "PERMISSION") || strings.Contains(code, "UNAUTHORIZED"):
		return false, &cloud.CloudError{Kind: cloud.ErrAuth, Message: fmt.Sprintf("可用区 %s %s权限不足：%s", zone, action, detail)}
	case code == "RESOURCE_NOT_FOUND" || code == "NOT_FOUND" || strings.HasSuffix(code, "_NOT_FOUND"):
		return false, &cloud.CloudError{Kind: cloud.ErrNotFound, Message: fmt.Sprintf("可用区 %s %s资源不存在：%s", zone, action, detail)}
	case strings.Contains(code, "INVALID") || strings.Contains(code, "BAD_REQUEST") || strings.Contains(code, "CONDITION_NOT_MET"):
		return false, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: fmt.Sprintf("可用区 %s %s配置无效：%s", zone, action, detail)}
	default:
		return false, &cloud.CloudError{Kind: cloud.ErrTransient, Message: fmt.Sprintf("可用区 %s %s操作返回错误：%s", zone, action, detail)}
	}
}

func resolveDiskType(diskType, zone string) string {
	if strings.Contains(diskType, "/") {
		return diskType
	}
	return fmt.Sprintf("zones/%s/diskTypes/%s", zone, diskType)
}

func (p *provider) buildInsertPayload(
	spec cloud.CreateSpec,
	tpl TemplateConfig,
	zone string,
	labels map[string]string,
	metaKey, script string,
	cacheDisk *resolvedCacheDisk,
) insertInstanceRequest {
	machineType := tpl.MachineType
	if !strings.Contains(machineType, "/") {
		machineType = fmt.Sprintf("zones/%s/machineTypes/%s", zone, machineType)
	}
	nic := networkInterface{
		Network:    p.cfg.Network,
		Subnetwork: resolveSubnetwork(p.cfg.Subnetwork, zone),
	}
	if tpl.HasExternalIP() {
		nic.AccessConfigs = []accessConfig{{
			Type:        "ONE_TO_ONE_NAT",
			Name:        "External NAT",
			NetworkTier: tpl.EffectiveNetworkTier(),
		}}
	}

	disks := []attachedDisk{{
		Boot:       true,
		AutoDelete: true,
		InitializeParams: &diskInitializeParams{
			SourceImage: tpl.Image,
			DiskSizeGB:  tpl.DiskSizeGB,
			DiskType:    resolveDiskType(tpl.DiskType, zone),
		},
	}}
	if cacheDisk != nil {
		if cacheDisk.reuse {
			disks = append(disks, attachedDisk{
				Type:       "PERSISTENT",
				Boot:       false,
				AutoDelete: false,
				DeviceName: cacheDisk.deviceName,
				Mode:       "READ_WRITE",
				Source:     cacheDisk.providerRef,
			})
		} else {
			diskLabels := maps.Clone(labels)
			diskLabels[labelDiskRole] = labelDiskRoleCache
			disks = append(disks, attachedDisk{
				Type:       "PERSISTENT",
				Boot:       false,
				AutoDelete: false,
				DeviceName: cacheDisk.deviceName,
				Mode:       "READ_WRITE",
				InitializeParams: &diskInitializeParams{
					DiskName:   cacheDisk.name,
					DiskSizeGB: cacheDisk.sizeGB,
					DiskType:   resolveDiskType(cacheDisk.diskType, zone),
					Labels:     diskLabels,
				},
			})
		}
	}

	req := insertInstanceRequest{
		Name:              spec.Name,
		MachineType:       machineType,
		Labels:            labels,
		Disks:             disks,
		NetworkInterfaces: []networkInterface{nic},
		Metadata: &instanceMetadata{
			Items: []metadataItem{{Key: metaKey, Value: script}},
		},
	}
	if len(tpl.NetworkTags) > 0 {
		req.Tags = &networkTagsPayload{Items: tpl.NetworkTags}
	}
	if p.cfg.ServiceAccountEmail != "" {
		req.ServiceAccounts = []instanceServiceAccount{{
			Email:  p.cfg.ServiceAccountEmail,
			Scopes: []string{"https://www.googleapis.com/auth/cloud-platform"},
		}}
	}
	if spec.Spot {
		req.Scheduling = &instanceSchedulingConfig{
			ProvisioningModel:         "SPOT",
			InstanceTerminationAction: "DELETE",
			OnHostMaintenance:         "TERMINATE",
			AutomaticRestart:          false,
		}
	}
	return req
}

func resolveSubnetwork(subnetwork, zone string) string {
	if subnetwork == "" || strings.Contains(subnetwork, "/") {
		return subnetwork
	}
	if idx := strings.LastIndex(zone, "-"); idx > 0 {
		return fmt.Sprintf("regions/%s/subnetworks/%s", zone[:idx], subnetwork)
	}
	return subnetwork
}

type gcpInstanceResource struct {
	Name              string            `json:"name"`
	Zone              string            `json:"zone"`
	SelfLink          string            `json:"selfLink"`
	Status            string            `json:"status"`
	Labels            map[string]string `json:"labels"`
	CreationTimestamp string            `json:"creationTimestamp"`
}

func (p *provider) DeleteInstance(ctx context.Context, spec cloud.DeleteSpec) error {
	zone, name := resolveZoneAndName(spec.Zone, spec.Name, spec.ProviderRef)
	if zone == "" || name == "" {
		return &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "删除实例需要提供有效的 zone 与 name（或 provider_ref）"}
	}
	wantCluster := SanitizeLabel(cmp.Or(spec.ClusterTag, p.cfg.ClusterTag, defaultClusterTag))
	if wantCluster == "" {
		return &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "cluster_tag 清理后为空"}
	}

	endpoint := fmt.Sprintf("%s/compute/v1/projects/%s/zones/%s/instances/%s",
		p.apiURL, url.PathEscape(p.cfg.ProjectID), url.PathEscape(zone), url.PathEscape(name))

	// 删除前强制 GET 核验标签，防止误删非 Kiln 或其他集群的虚拟机。
	status, body, err := p.doJSON(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return nil
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return classifyComputeError(status, body, fmt.Sprintf("查询待删除实例 %s 失败", name))
	}

	var inst gcpInstanceResource
	if err := json.Unmarshal(body, &inst); err != nil {
		return &cloud.CloudError{Kind: cloud.ErrTransient, Message: "解析待删除实例详情失败", Err: err}
	}
	if inst.Labels[labelManagedBy] != labelManagedByValue || inst.Labels[labelCluster] != wantCluster {
		return &cloud.CloudError{
			Kind: cloud.ErrInvalidConfig,
			Message: fmt.Sprintf("拒绝删除实例 %s（zone=%s）：标签不满足安全校验（期望 %s=%s 且 %s=%s，实际 %s=%q、%s=%q）",
				name, zone,
				labelManagedBy, labelManagedByValue, labelCluster, wantCluster,
				labelManagedBy, inst.Labels[labelManagedBy], labelCluster, inst.Labels[labelCluster]),
		}
	}

	delStatus, delBody, err := p.doJSON(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	if delStatus == http.StatusNotFound {
		return nil
	}
	if delStatus < http.StatusOK || delStatus >= http.StatusMultipleChoices {
		return classifyComputeError(delStatus, delBody, fmt.Sprintf("删除实例 %s 失败", name))
	}
	delAction := "删除实例 " + name
	op, err := parseZoneOperation(delBody, delAction)
	if err != nil {
		return err
	}
	if op.Status != "" && !strings.EqualFold(op.Status, "DONE") {
		if strings.TrimSpace(op.Name) == "" && op.SelfLink == "" {
			return p.waitResourceAbsent(ctx, endpoint, "实例 "+name)
		}
		op, err = p.waitZoneOperation(ctx, zone, op, delAction)
		if err != nil {
			if errors.Is(err, errOperationNotFound) {
				return p.waitResourceAbsent(ctx, endpoint, "实例 "+name)
			}
			return err
		}
	}
	if _, opErr := classifyZoneOpError(zone, op, delAction); opErr != nil {
		if cloud.IsKind(opErr, cloud.ErrNotFound) {
			return nil
		}
		return opErr
	}
	return nil
}

func (p *provider) waitResourceAbsent(ctx context.Context, endpoint, resourceLabel string) error {
	waitCtx, cancel := context.WithTimeout(ctx, p.opWaitTimeout)
	defer cancel()
	delay := p.opPollInterval
	maxDelay := p.opPollInterval * opPollMaxMultiplier
	for {
		status, body, err := p.doJSON(waitCtx, http.MethodGet, endpoint, nil)
		if err != nil {
			if waitCtx.Err() != nil {
				return &cloud.CloudError{
					Kind:    cloud.ErrTransient,
					Message: fmt.Sprintf("等待%s删除完成超时或被取消", resourceLabel),
					Err:     waitCtx.Err(),
				}
			}
			if !cloud.IsKind(err, cloud.ErrTransient) {
				return err
			}
		} else {
			if status == http.StatusNotFound {
				return nil
			}
			if !httpretry.Retryable(status) && (status < http.StatusOK || status >= http.StatusMultipleChoices) {
				return classifyComputeError(status, body, fmt.Sprintf("确认删除%s失败", resourceLabel))
			}
		}
		if err := httpretry.Sleep(waitCtx, delay); err != nil {
			return &cloud.CloudError{
				Kind:    cloud.ErrTransient,
				Message: fmt.Sprintf("等待%s删除完成超时或被取消", resourceLabel),
				Err:     err,
			}
		}
		delay = nextPollDelay(delay, maxDelay)
	}
}

type gcpDiskResource struct {
	Name              string            `json:"name"`
	Zone              string            `json:"zone"`
	SelfLink          string            `json:"selfLink"`
	Status            string            `json:"status"`
	Labels            map[string]string `json:"labels"`
	Users             []string          `json:"users"`
	CreationTimestamp string            `json:"creationTimestamp"`
}

func (p *provider) DeleteDisk(ctx context.Context, spec cloud.DeleteDiskSpec) error {
	zone, name := resolveDiskZoneAndName(spec.Zone, spec.Name, spec.ProviderRef)
	if zone == "" || name == "" {
		return &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "删除缓存数据盘需要提供有效的 zone 与 name（或 provider_ref）"}
	}
	wantCluster := SanitizeLabel(cmp.Or(spec.ClusterTag, p.cfg.ClusterTag, defaultClusterTag))
	if wantCluster == "" {
		return &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "cluster_tag 清理后为空"}
	}

	endpoint := fmt.Sprintf("%s/compute/v1/projects/%s/zones/%s/disks/%s",
		p.apiURL, url.PathEscape(p.cfg.ProjectID), url.PathEscape(zone), url.PathEscape(name))

	status, body, err := p.doJSON(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return &cloud.CloudError{
			Kind:    cloud.ErrNotFound,
			Message: fmt.Sprintf("待删除缓存数据盘 %s（zone=%s）不存在", name, zone),
		}
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return classifyComputeError(status, body, fmt.Sprintf("查询待删除缓存数据盘 %s 失败", name))
	}

	var disk gcpDiskResource
	if err := json.Unmarshal(body, &disk); err != nil {
		return &cloud.CloudError{Kind: cloud.ErrTransient, Message: "解析待删除缓存数据盘详情失败", Err: err}
	}
	if disk.Labels[labelManagedBy] != labelManagedByValue ||
		disk.Labels[labelCluster] != wantCluster ||
		disk.Labels[labelDiskRole] != labelDiskRoleCache {
		return &cloud.CloudError{
			Kind: cloud.ErrInvalidConfig,
			Message: fmt.Sprintf("拒绝删除磁盘 %s（zone=%s）：标签不满足安全校验（期望 %s=%s、%s=%s 且 %s=%s，实际 %s=%q、%s=%q、%s=%q）",
				name, zone,
				labelManagedBy, labelManagedByValue, labelCluster, wantCluster, labelDiskRole, labelDiskRoleCache,
				labelManagedBy, disk.Labels[labelManagedBy], labelCluster, disk.Labels[labelCluster], labelDiskRole, disk.Labels[labelDiskRole]),
		}
	}
	if len(disk.Users) > 0 {
		return &cloud.CloudError{
			Kind:    cloud.ErrDiskInUse,
			Message: fmt.Sprintf("拒绝删除磁盘 %s（zone=%s）：仍被实例使用（%s）", name, zone, strings.Join(disk.Users, ", ")),
		}
	}

	delStatus, delBody, err := p.doJSON(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	if delStatus == http.StatusNotFound {
		return &cloud.CloudError{
			Kind:    cloud.ErrNotFound,
			Message: fmt.Sprintf("待删除缓存数据盘 %s（zone=%s）不存在", name, zone),
		}
	}
	if delStatus < http.StatusOK || delStatus >= http.StatusMultipleChoices {
		return classifyComputeError(delStatus, delBody, fmt.Sprintf("删除缓存数据盘 %s 失败", name))
	}
	delAction := "删除缓存数据盘 " + name
	op, err := parseZoneOperation(delBody, delAction)
	if err != nil {
		return err
	}
	if op.Status != "" && !strings.EqualFold(op.Status, "DONE") {
		if strings.TrimSpace(op.Name) == "" && op.SelfLink == "" {
			return p.waitResourceAbsent(ctx, endpoint, "缓存数据盘 "+name)
		}
		op, err = p.waitZoneOperation(ctx, zone, op, delAction)
		if err != nil {
			if errors.Is(err, errOperationNotFound) {
				return p.waitResourceAbsent(ctx, endpoint, "缓存数据盘 "+name)
			}
			return err
		}
	}
	if _, opErr := classifyZoneOpError(zone, op, delAction); opErr != nil {
		return opErr
	}
	return nil
}

type aggregatedDisksResponse struct {
	Items map[string]struct {
		Disks []gcpDiskResource `json:"disks"`
	} `json:"items"`
	NextPageToken string `json:"nextPageToken"`
}

func (p *provider) ListDisks(ctx context.Context, filter cloud.ListFilter) ([]cloud.RemoteDisk, error) {
	clusterTag := SanitizeLabel(cmp.Or(filter.ClusterTag, p.cfg.ClusterTag, defaultClusterTag))
	if clusterTag == "" {
		return nil, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "cluster_tag 清理后为空"}
	}
	gcpFilter := fmt.Sprintf("labels.%s=%s AND labels.%s=%s AND labels.%s=%s",
		labelManagedBy, labelManagedByValue,
		labelCluster, clusterTag,
		labelDiskRole, labelDiskRoleCache)

	base := fmt.Sprintf("%s/compute/v1/projects/%s/aggregated/disks",
		p.apiURL, url.PathEscape(p.cfg.ProjectID))

	var out []cloud.RemoteDisk
	pageToken := ""
	for {
		q := url.Values{"filter": {gcpFilter}}
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		endpoint := base + "?" + q.Encode()

		status, body, err := p.doJSON(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		if status < http.StatusOK || status >= http.StatusMultipleChoices {
			return nil, classifyComputeError(status, body, "列举 GCP 托管缓存数据盘失败")
		}
		var page aggregatedDisksResponse
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, &cloud.CloudError{Kind: cloud.ErrTransient, Message: "解析 GCP 缓存数据盘列表失败", Err: err}
		}
		for scopeKey, scoped := range page.Items {
			fallbackZone := lastPathSegment(scopeKey)
			for _, disk := range scoped.Disks {
				zone := cmp.Or(lastPathSegment(disk.Zone), fallbackZone)
				var createdAt time.Time
				if disk.CreationTimestamp != "" {
					if ts, err := time.Parse(time.RFC3339Nano, disk.CreationTimestamp); err == nil {
						createdAt = ts
					}
				}
				ref := cmp.Or(disk.SelfLink, fmt.Sprintf("projects/%s/zones/%s/disks/%s", p.cfg.ProjectID, zone, disk.Name))
				out = append(out, cloud.RemoteDisk{
					Name:        disk.Name,
					Zone:        zone,
					ProviderRef: ref,
					Status:      disk.Status,
					Labels:      maps.Clone(disk.Labels),
					Users:       slices.Clone(disk.Users),
					CreatedAt:   createdAt,
				})
			}
		}
		if page.NextPageToken == "" {
			break
		}
		pageToken = page.NextPageToken
	}

	slices.SortFunc(out, func(a, b cloud.RemoteDisk) int {
		if c := strings.Compare(a.Zone, b.Zone); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

type aggregatedInstancesResponse struct {
	Items map[string]struct {
		Instances []gcpInstanceResource `json:"instances"`
	} `json:"items"`
	NextPageToken string `json:"nextPageToken"`
}

func (p *provider) ListInstances(ctx context.Context, filter cloud.ListFilter) ([]cloud.RemoteInstance, error) {
	clusterTag := SanitizeLabel(cmp.Or(filter.ClusterTag, p.cfg.ClusterTag, defaultClusterTag))
	if clusterTag == "" {
		return nil, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "cluster_tag 清理后为空"}
	}
	gcpFilter := fmt.Sprintf("labels.%s=%s AND labels.%s=%s",
		labelManagedBy, labelManagedByValue, labelCluster, clusterTag)

	base := fmt.Sprintf("%s/compute/v1/projects/%s/aggregated/instances",
		p.apiURL, url.PathEscape(p.cfg.ProjectID))

	var out []cloud.RemoteInstance
	pageToken := ""
	for {
		q := url.Values{"filter": {gcpFilter}}
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		endpoint := base + "?" + q.Encode()

		status, body, err := p.doJSON(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		if status < http.StatusOK || status >= http.StatusMultipleChoices {
			return nil, classifyComputeError(status, body, "列举 GCP 托管实例失败")
		}
		var page aggregatedInstancesResponse
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, &cloud.CloudError{Kind: cloud.ErrTransient, Message: "解析 GCP 实例列表失败", Err: err}
		}
		for scopeKey, scoped := range page.Items {
			fallbackZone := lastPathSegment(scopeKey)
			for _, inst := range scoped.Instances {
				zone := cmp.Or(lastPathSegment(inst.Zone), fallbackZone)
				var createdAt time.Time
				if inst.CreationTimestamp != "" {
					if ts, err := time.Parse(time.RFC3339Nano, inst.CreationTimestamp); err == nil {
						createdAt = ts
					}
				}
				ref := cmp.Or(inst.SelfLink, fmt.Sprintf("projects/%s/zones/%s/instances/%s", p.cfg.ProjectID, zone, inst.Name))
				out = append(out, cloud.RemoteInstance{
					Name:        inst.Name,
					Zone:        zone,
					ProviderRef: ref,
					Status:      inst.Status,
					Labels:      maps.Clone(inst.Labels),
					CreatedAt:   createdAt,
				})
			}
		}
		if page.NextPageToken == "" {
			break
		}
		pageToken = page.NextPageToken
	}

	slices.SortFunc(out, func(a, b cloud.RemoteInstance) int {
		if c := strings.Compare(a.Zone, b.Zone); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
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

type computeAPIErrorBody struct {
	Error struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Errors  []struct {
			Message string `json:"message"`
			Domain  string `json:"domain"`
			Reason  string `json:"reason"`
		} `json:"errors"`
	} `json:"error"`
}

func parseComputeErrorBody(body []byte) (reasons []string, message string) {
	var parsed computeAPIErrorBody
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, strings.TrimSpace(string(body))
	}
	for _, e := range parsed.Error.Errors {
		if e.Reason != "" {
			reasons = append(reasons, e.Reason)
		}
	}
	message = strings.TrimSpace(parsed.Error.Message)
	if message == "" && len(parsed.Error.Errors) > 0 {
		message = strings.TrimSpace(parsed.Error.Errors[0].Message)
	}
	if message == "" {
		message = strings.TrimSpace(string(body))
	}
	return reasons, message
}

func isZoneFallbackReason(reason, message string) bool {
	upperReason := strings.ToUpper(reason)
	upperMsg := strings.ToUpper(message)
	return upperReason == "ZONE_RESOURCE_POOL_EXHAUSTED" ||
		upperReason == "ZONE_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS" ||
		upperReason == "QUOTA_EXCEEDED" ||
		strings.Contains(upperMsg, "ZONE_RESOURCE_POOL_EXHAUSTED") ||
		strings.Contains(upperMsg, "QUOTA_EXCEEDED")
}

func shouldFallbackZone(status int, body []byte) bool {
	if status == http.StatusServiceUnavailable {
		return true
	}
	reasons, msg := parseComputeErrorBody(body)
	if isZoneFallbackReason("", msg) {
		return true
	}
	for _, r := range reasons {
		if isZoneFallbackReason(r, "") {
			return true
		}
	}
	return false
}

func classifyComputeError(status int, body []byte, action string) error {
	reasons, msg := parseComputeErrorBody(body)
	kind := cloud.ErrTransient

	switch {
	case hasReasonOrMessage(reasons, msg, "ZONE_RESOURCE_POOL_EXHAUSTED"):
		kind = cloud.ErrStockout
	case hasReasonOrMessage(reasons, msg, "QUOTA_EXCEEDED"):
		kind = cloud.ErrQuota
	case isDiskInUseError(reasons, msg):
		kind = cloud.ErrDiskInUse
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		kind = cloud.ErrAuth
	case status == http.StatusNotFound || hasReasonOrMessage(reasons, msg, "RESOURCE_NOT_FOUND"):
		kind = cloud.ErrNotFound
	case status == http.StatusBadRequest:
		kind = cloud.ErrInvalidConfig
	case httpretry.Retryable(status):
		kind = cloud.ErrTransient
	}

	return &cloud.CloudError{
		Kind:    kind,
		Message: fmt.Sprintf("%s（HTTP %d）：%s", action, status, msg),
	}
}

func isDiskInUseError(codes []string, msg string) bool {
	upperMsg := strings.ToUpper(msg)
	if strings.Contains(upperMsg, "RESOURCE_IN_USE") ||
		strings.Contains(upperMsg, "DISK_IN_USE") ||
		strings.Contains(upperMsg, "IS ALREADY BEING USED BY") ||
		strings.Contains(upperMsg, "ALREADY IN USE") {
		return true
	}
	for _, c := range codes {
		upper := strings.ToUpper(c)
		if strings.Contains(upper, "RESOURCE_IN_USE") ||
			strings.Contains(upper, "RESOURCEINUSE") ||
			strings.Contains(upper, "DISK_IN_USE") ||
			strings.Contains(upper, "DISKINUSE") {
			return true
		}
	}
	return false
}

func hasReasonOrMessage(reasons []string, msg, needle string) bool {
	if strings.Contains(strings.ToUpper(msg), needle) {
		return true
	}
	for _, r := range reasons {
		if strings.Contains(strings.ToUpper(r), needle) {
			return true
		}
	}
	return false
}

func resolveZoneAndName(zone, name, providerRef string) (resolvedZone, resolvedName string) {
	resolvedZone = strings.TrimSpace(zone)
	resolvedName = strings.TrimSpace(name)
	if resolvedZone != "" && resolvedName != "" {
		return resolvedZone, resolvedName
	}
	refZone, refName := parseInstanceRef(providerRef)
	return cmp.Or(resolvedZone, refZone), cmp.Or(resolvedName, refName)
}

func parseInstanceRef(ref string) (zone, name string) {
	parts := strings.Split(strings.TrimSpace(ref), "/")
	for i := range len(parts) - 1 {
		switch parts[i] {
		case "zones":
			zone = parts[i+1]
		case "instances":
			name = parts[i+1]
		}
	}
	return zone, name
}

func resolveDiskZoneAndName(zone, name, providerRef string) (resolvedZone, resolvedName string) {
	resolvedZone = strings.TrimSpace(zone)
	resolvedName = strings.TrimSpace(name)
	if resolvedZone != "" && resolvedName != "" {
		return resolvedZone, resolvedName
	}
	refZone, refName := parseDiskRef(providerRef)
	return cmp.Or(resolvedZone, refZone), cmp.Or(resolvedName, refName)
}

func parseDiskRef(ref string) (zone, name string) {
	parts := strings.Split(strings.TrimSpace(ref), "/")
	for i := range len(parts) - 1 {
		switch parts[i] {
		case "zones":
			zone = parts[i+1]
		case "disks":
			name = parts[i+1]
		}
	}
	return zone, name
}

func lastPathSegment(s string) string {
	s = strings.TrimRight(strings.TrimSpace(s), "/")
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		return s[idx+1:]
	}
	return s
}
