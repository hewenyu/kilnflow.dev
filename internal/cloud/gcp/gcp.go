// Package gcp 实现基于 Google Compute Engine REST API 的弹性 Runner 云驱动。
package gcp

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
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

	defaultHTTPTimeout = 30 * time.Second
	maxResponseBytes   = 16 << 20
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

func (d *driver) Kind() cloud.Kind { return cloud.KindGCP }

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
	crmURL := d.opts.resourceManagerURL
	if crmURL == "" {
		if apiURL != defaultAPIURL {
			crmURL = apiURL
		} else {
			crmURL = defaultResourceManagerURL
		}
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
		tokens = &wifTokenSource{
			signer:            d.opts.oidcSigner,
			audience:          cfg.WIFAudience,
			subject:           cfg.WIFSubject,
			impersonateSA:     cfg.ImpersonateServiceAccount,
			stsURL:            cmp.Or(d.opts.stsURL, cfg.STSURL, defaultSTSURL),
			iamCredentialsURL: cmp.Or(d.opts.iamCredentialsURL, cfg.IAMCredentialsURL, defaultIAMCredentialsURL),
			httpClient:        httpClient,
			now:               nowFn,
		}
	default:
		sa, err := parseServiceAccount(credsJSON)
		if err != nil {
			return nil, err
		}
		oauthURL := cmp.Or(d.opts.oauthURL, cfg.TokenURL, sa.TokenURI, defaultOAuthURL)
		tokens = &tokenSource{
			sa:         sa,
			oauthURL:   oauthURL,
			httpClient: httpClient,
			now:        nowFn,
		}
	}

	return &provider{
		cfg:        cfg,
		apiURL:     apiURL,
		crmURL:     crmURL,
		httpClient: httpClient,
		tokens:     tokens,
	}, nil
}

type provider struct {
	cfg        ProviderConfig
	apiURL     string
	crmURL     string
	httpClient *http.Client
	tokens     accessTokenSource
}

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
	Boot             bool                 `json:"boot"`
	AutoDelete       bool                 `json:"autoDelete"`
	InitializeParams diskInitializeParams `json:"initializeParams"`
}

type diskInitializeParams struct {
	SourceImage string `json:"sourceImage"`
	DiskSizeGB  int64  `json:"diskSizeGb"`
	DiskType    string `json:"diskType"`
}

type networkInterface struct {
	Network       string         `json:"network"`
	Subnetwork    string         `json:"subnetwork,omitempty"`
	AccessConfigs []accessConfig `json:"accessConfigs,omitempty"`
}

type accessConfig struct {
	Type string `json:"type"`
	Name string `json:"name"`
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
	for _, zone := range tpl.Zones {
		payload := p.buildInsertPayload(spec, tpl, zone, labels, metaKey, script)
		endpoint := fmt.Sprintf("%s/compute/v1/projects/%s/zones/%s/instances",
			p.apiURL, url.PathEscape(p.cfg.ProjectID), url.PathEscape(zone))
		if spec.RequestID != "" {
			endpoint += "?requestId=" + url.QueryEscape(spec.RequestID)
		}

		status, body, err := p.doJSON(ctx, http.MethodPost, endpoint, payload)
		if err != nil {
			return cloud.CreateResult{}, err
		}
		if status >= http.StatusOK && status < http.StatusMultipleChoices {
			var op zoneOperationResponse
			_ = json.Unmarshal(body, &op)
			if op.Error != nil && len(op.Error.Errors) > 0 {
				if isZoneFallbackReason(op.Error.Errors[0].Code, op.Error.Errors[0].Message) {
					lastZoneErr = &cloud.CloudError{
						Kind:    cloud.ErrStockout,
						Message: fmt.Sprintf("可用区 %s 无法创建实例：%s", zone, op.Error.Errors[0].Message),
					}
					continue
				}
				return cloud.CreateResult{}, &cloud.CloudError{
					Kind:    cloud.ErrTransient,
					Message: fmt.Sprintf("可用区 %s 操作返回错误：%s", zone, op.Error.Errors[0].Message),
				}
			}
			ref := op.TargetLink
			if ref == "" {
				ref = fmt.Sprintf("projects/%s/zones/%s/instances/%s", p.cfg.ProjectID, zone, spec.Name)
			}
			return cloud.CreateResult{
				Zone:        zone,
				ProviderRef: ref,
				Labels:      maps.Clone(labels),
			}, nil
		}

		if shouldFallbackZone(status, body) {
			lastZoneErr = classifyComputeError(status, body, fmt.Sprintf("可用区 %s 创建实例失败", zone))
			continue
		}
		return cloud.CreateResult{}, classifyComputeError(status, body, fmt.Sprintf("可用区 %s 创建实例失败", zone))
	}

	return cloud.CreateResult{}, &cloud.CloudError{
		Kind:    cloud.ErrStockout,
		Message: fmt.Sprintf("所有候选可用区（%s）均因容量或配额不足无法创建实例", strings.Join(tpl.Zones, ",")),
		Err:     lastZoneErr,
	}
}

func (p *provider) buildInsertPayload(spec cloud.CreateSpec, tpl TemplateConfig, zone string, labels map[string]string, metaKey, script string) insertInstanceRequest {
	machineType := tpl.MachineType
	if !strings.Contains(machineType, "/") {
		machineType = fmt.Sprintf("zones/%s/machineTypes/%s", zone, machineType)
	}
	diskType := tpl.DiskType
	if !strings.Contains(diskType, "/") {
		diskType = fmt.Sprintf("zones/%s/diskTypes/%s", zone, diskType)
	}
	nic := networkInterface{
		Network:    p.cfg.Network,
		Subnetwork: resolveSubnetwork(p.cfg.Subnetwork, zone),
	}
	if tpl.HasExternalIP() {
		nic.AccessConfigs = []accessConfig{{Type: "ONE_TO_ONE_NAT", Name: "External NAT"}}
	}

	req := insertInstanceRequest{
		Name:        spec.Name,
		MachineType: machineType,
		Labels:      labels,
		Disks: []attachedDisk{{
			Boot:       true,
			AutoDelete: true,
			InitializeParams: diskInitializeParams{
				SourceImage: tpl.Image,
				DiskSizeGB:  tpl.DiskSizeGB,
				DiskType:    diskType,
			},
		}},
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
	return nil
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
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		kind = cloud.ErrAuth
	case status == http.StatusNotFound:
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

func lastPathSegment(s string) string {
	s = strings.TrimRight(strings.TrimSpace(s), "/")
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		return s[idx+1:]
	}
	return s
}
