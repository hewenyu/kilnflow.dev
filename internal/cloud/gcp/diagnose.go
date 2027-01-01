package gcp

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
)

const (
	capabilityLiveCreate = "compute.instances.live_create"
)

var iamProbePermissions = []string{
	"compute.instances.create",
	"compute.instances.delete",
	"compute.instances.get",
	"compute.instances.list",
	"compute.instances.setMetadata",
	"compute.instances.setLabels",
	"compute.disks.create",
	"compute.images.useReadOnly",
	"compute.subnetworks.use",
	"compute.subnetworks.useExternalIp",
}

const iamPermServiceAccountActAs = "iam.serviceAccounts.actAs"

func (p *provider) requiredIAMPermissions() []string {
	perms := slices.Clone(iamProbePermissions)
	if p.cfg.ServiceAccountEmail != "" {
		perms = append(perms, iamPermServiceAccountActAs)
	}
	return perms
}

type gcpNetworkResource struct {
	Name     string `json:"name"`
	SelfLink string `json:"selfLink"`
}

type gcpSubnetworkResource struct {
	Name     string `json:"name"`
	Region   string `json:"region"`
	Network  string `json:"network"`
	SelfLink string `json:"selfLink"`
}

type testIAMPermissionsRequest struct {
	Permissions []string `json:"permissions"`
}

type testIAMPermissionsResponse struct {
	Permissions []string `json:"permissions"`
}

func (p *provider) DiagnoseConnection(ctx context.Context) (*cloud.ConnectionReport, error) {
	report := &cloud.ConnectionReport{
		OK:       true,
		AuthMode: p.tokens.AuthMode(),
		Identity: p.tokens.Identity(),
	}
	var firstErr error
	failed := map[string]bool{}
	recordFailure := func(name string, err error) {
		report.OK = false
		failed[name] = true
		if firstErr == nil {
			firstErr = err
			report.ErrorMessage = err.Error()
		}
		report.Checks = append(report.Checks, cloud.ConnectionCheck{
			Name:    name,
			Status:  cloud.CheckStatusFailed,
			Message: err.Error(),
		})
	}
	addVerified := func(caps ...string) {
		for _, c := range caps {
			if c != "" && !failed[c] && !slices.Contains(report.Verified, c) {
				report.Verified = append(report.Verified, c)
			}
		}
	}
	addUnverified := func(caps ...string) {
		for _, c := range caps {
			if c != "" && !failed[c] && !slices.Contains(report.Verified, c) && !slices.Contains(report.Unverified, c) {
				report.Unverified = append(report.Unverified, c)
			}
		}
	}

	if _, err := p.tokens.Token(ctx); err != nil {
		recordFailure("auth", err)
		addUnverified("compute.projects.get", "compute.instances.list", "compute.disks.list", capabilityLiveCreate)
		return report, firstErr
	}
	report.Checks = append(report.Checks, cloud.ConnectionCheck{
		Name:    "auth",
		Status:  cloud.CheckStatusVerified,
		Message: fmt.Sprintf("认证模式 %s，控制面身份 %s", report.AuthMode, report.Identity),
	})
	addVerified("auth")

	if err := p.TestConnection(ctx); err != nil {
		recordFailure("compute.projects.get", err)
	} else {
		report.Checks = append(report.Checks, cloud.ConnectionCheck{
			Name:    "compute.projects.get",
			Status:  cloud.CheckStatusVerified,
			Message: fmt.Sprintf("项目 %s 可访问", p.cfg.ProjectID),
		})
		addVerified("compute.projects.get")
	}

	if instances, err := p.ListInstances(ctx, cloud.ListFilter{ClusterTag: p.cfg.ClusterTag}); err != nil {
		recordFailure("compute.instances.list", err)
	} else {
		report.Checks = append(report.Checks, cloud.ConnectionCheck{
			Name:    "compute.instances.list",
			Status:  cloud.CheckStatusVerified,
			Message: fmt.Sprintf("已列举当前集群托管实例（%d 台）", len(instances)),
		})
		addVerified("compute.instances.list")
	}

	p.checkCacheDisksList(ctx, report, addVerified, addUnverified)
	p.checkNetworkAndSubnetwork(ctx, report, recordFailure, addVerified, addUnverified)
	p.checkIAMPermissions(ctx, report, recordFailure, addVerified, addUnverified)
	addUnverified(capabilityLiveCreate)

	return report, firstErr
}

func (p *provider) checkCacheDisksList(
	ctx context.Context,
	report *cloud.ConnectionReport,
	addVerified func(...string),
	addUnverified func(...string),
) {
	disks, err := p.ListDisks(ctx, cloud.ListFilter{ClusterTag: p.cfg.ClusterTag})
	if err == nil {
		report.Checks = append(report.Checks, cloud.ConnectionCheck{
			Name:    "compute.disks.list",
			Status:  cloud.CheckStatusVerified,
			Message: fmt.Sprintf("已列举当前集群缓存盘（%d 块）", len(disks)),
		})
		addVerified("compute.disks.list")
		return
	}
	msg := fmt.Sprintf("未能探测 compute.disks.list（若启用缓存数据盘模板需授予该权限）：%v", err)
	if cloud.IsKind(err, cloud.ErrAuth) {
		msg = fmt.Sprintf("无权列举缓存盘（compute.disks.list），若需启用缓存数据盘请授予该只读权限：%v", err)
	}
	report.Checks = append(report.Checks, cloud.ConnectionCheck{
		Name:    "compute.disks.list",
		Status:  cloud.CheckStatusUnverified,
		Message: msg,
	})
	addUnverified("compute.disks.list")
}

func (p *provider) checkNetworkAndSubnetwork(
	ctx context.Context,
	report *cloud.ConnectionReport,
	recordFailure func(string, error),
	addVerified func(...string),
	addUnverified func(...string),
) {
	netProj, netName, isDefault, err := parseNetworkRef(p.cfg.Network, p.cfg.ProjectID)
	if err != nil {
		recordFailure("compute.networks.get", err)
		return
	}
	if !isDefault {
		endpoint := fmt.Sprintf("%s/compute/v1/projects/%s/global/networks/%s",
			p.apiURL, url.PathEscape(netProj), url.PathEscape(netName))
		status, body, reqErr := p.doJSON(ctx, http.MethodGet, endpoint, nil)
		switch {
		case reqErr != nil:
			recordFailure("compute.networks.get", reqErr)
		case status < http.StatusOK || status >= http.StatusMultipleChoices:
			recordFailure("compute.networks.get", classifyComputeError(status, body, fmt.Sprintf("校验网络 %s 失败", netName)))
		default:
			var netRes gcpNetworkResource
			_ = json.Unmarshal(body, &netRes)
			report.Checks = append(report.Checks, cloud.ConnectionCheck{
				Name:    "compute.networks.get",
				Status:  cloud.CheckStatusVerified,
				Message: fmt.Sprintf("网络 %s 存在（项目 %s）", netName, netProj),
			})
			addVerified("compute.networks.get")
		}
	}

	if p.cfg.Subnetwork == "" {
		return
	}
	subProj, region, subName, bare, subErr := parseSubnetworkRef(p.cfg.Subnetwork, p.cfg.ProjectID)
	if subErr != nil {
		recordFailure("compute.subnetworks.get", subErr)
		return
	}
	if bare {
		report.Checks = append(report.Checks, cloud.ConnectionCheck{
			Name:    "compute.subnetworks.get",
			Status:  cloud.CheckStatusUnverified,
			Message: fmt.Sprintf("子网 %q 未包含区域前缀，无法校验区域归属，建议使用 regions/<region>/subnetworks/<name>", p.cfg.Subnetwork),
		})
		addUnverified("compute.subnetworks.get")
		return
	}
	endpoint := fmt.Sprintf("%s/compute/v1/projects/%s/regions/%s/subnetworks/%s",
		p.apiURL, url.PathEscape(subProj), url.PathEscape(region), url.PathEscape(subName))
	status, body, reqErr := p.doJSON(ctx, http.MethodGet, endpoint, nil)
	if reqErr != nil {
		recordFailure("compute.subnetworks.get", reqErr)
		return
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		recordFailure("compute.subnetworks.get", classifyComputeError(status, body, fmt.Sprintf("校验子网 %s（区域 %s）失败", subName, region)))
		return
	}
	var subRes gcpSubnetworkResource
	if err := json.Unmarshal(body, &subRes); err != nil {
		recordFailure("compute.subnetworks.get", &cloud.CloudError{Kind: cloud.ErrTransient, Message: "解析子网响应失败", Err: err})
		return
	}
	if subRes.Region != "" && lastPathSegment(subRes.Region) != region {
		recordFailure("compute.subnetworks.get", &cloud.CloudError{
			Kind:    cloud.ErrInvalidConfig,
			Message: fmt.Sprintf("子网 %s 所属区域为 %s，与配置区域 %s 不一致", subName, lastPathSegment(subRes.Region), region),
		})
		return
	}
	if subRes.Network != "" {
		resNetProj, resNetName, _, parseErr := parseNetworkRef(subRes.Network, subProj)
		if parseErr == nil && (resNetName != netName || (resNetProj != "" && netProj != "" && resNetProj != netProj)) {
			recordFailure("compute.subnetworks.get", &cloud.CloudError{
				Kind:    cloud.ErrInvalidConfig,
				Message: fmt.Sprintf("子网 %s 归属于网络 %s/%s，与配置网络 %s/%s 不一致", subName, resNetProj, resNetName, netProj, netName),
			})
			return
		}
	}
	report.Checks = append(report.Checks, cloud.ConnectionCheck{
		Name:    "compute.subnetworks.get",
		Status:  cloud.CheckStatusVerified,
		Message: fmt.Sprintf("子网 %s 存在于区域 %s（项目 %s）", subName, region, subProj),
	})
	addVerified("compute.subnetworks.get")
}

func (p *provider) checkIAMPermissions(
	ctx context.Context,
	report *cloud.ConnectionReport,
	recordFailure func(string, error),
	addVerified func(...string),
	addUnverified func(...string),
) {
	probePerms := p.requiredIAMPermissions()
	endpoint := fmt.Sprintf("%s/v1/projects/%s:testIamPermissions", p.crmURL, url.PathEscape(p.cfg.ProjectID))
	status, body, err := p.doJSON(ctx, http.MethodPost, endpoint, testIAMPermissionsRequest{Permissions: probePerms})
	if err != nil {
		report.Checks = append(report.Checks, cloud.ConnectionCheck{
			Name:    "iam.permissions",
			Status:  cloud.CheckStatusUnverified,
			Message: fmt.Sprintf("跳过可选 testIamPermissions 探测：%v", err),
		})
		addUnverified(probePerms...)
		return
	}
	if status == http.StatusForbidden || status == http.StatusNotFound || status == http.StatusUnauthorized {
		report.Checks = append(report.Checks, cloud.ConnectionCheck{
			Name:    "iam.permissions",
			Status:  cloud.CheckStatusUnverified,
			Message: fmt.Sprintf("无权调用 testIamPermissions（HTTP %d），实例创建/删除等写权限未静态验证", status),
		})
		addUnverified(probePerms...)
		return
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		report.Checks = append(report.Checks, cloud.ConnectionCheck{
			Name:    "iam.permissions",
			Status:  cloud.CheckStatusUnverified,
			Message: fmt.Sprintf("可选 testIamPermissions 返回 HTTP %d，写权限未静态验证", status),
		})
		addUnverified(probePerms...)
		return
	}
	var res testIAMPermissionsResponse
	if err := json.Unmarshal(body, &res); err != nil {
		report.Checks = append(report.Checks, cloud.ConnectionCheck{
			Name:    "iam.permissions",
			Status:  cloud.CheckStatusUnverified,
			Message: "解析 testIamPermissions 响应失败，写权限未静态验证",
		})
		addUnverified(probePerms...)
		return
	}
	granted := make(map[string]bool, len(res.Permissions))
	for _, perm := range res.Permissions {
		granted[perm] = true
		addVerified(perm)
	}
	var missing []string
	for _, perm := range probePerms {
		if !granted[perm] {
			missing = append(missing, perm)
		}
	}
	if len(missing) > 0 {
		recordFailure("iam.permissions", &cloud.CloudError{
			Kind:    cloud.ErrAuth,
			Message: "缺少所需的 GCP IAM 权限：" + strings.Join(missing, ", "),
		})
		return
	}
	report.Checks = append(report.Checks, cloud.ConnectionCheck{
		Name:    "iam.permissions",
		Status:  cloud.CheckStatusVerified,
		Message: fmt.Sprintf("已通过 testIamPermissions 验证 %d 项所需权限", len(probePerms)),
	})
}

func enforceCacheDiskDiagnostic(cfgJSON []byte, report *cloud.ConnectionReport) {
	if report == nil {
		return
	}
	var provCfg ProviderConfig
	if len(cfgJSON) > 0 {
		_ = json.Unmarshal(cfgJSON, &provCfg)
	}
	project := cmp.Or(strings.TrimSpace(provCfg.ProjectID), "<PROJECT_ID>")
	for i := range report.Checks {
		chk := &report.Checks[i]
		if chk.Name != "compute.disks.list" {
			continue
		}
		if chk.Status != cloud.CheckStatusUnverified && chk.Status != cloud.CheckStatusFailed {
			continue
		}
		detail := strings.TrimSpace(chk.Message)
		msg := fmt.Sprintf("该云账号下已存在启用缓存数据盘的模板，但 compute.disks.list 探测未通过。请为控制面服务账号补充最小只读磁盘列举权限（如：gcloud iam roles update <自定义角色> --project=%s --add-permissions=compute.disks.list）", project)
		if detail != "" {
			msg = fmt.Sprintf("该云账号下已存在启用缓存数据盘的模板，但 compute.disks.list 探测未通过（%s）。请为控制面服务账号补充最小只读磁盘列举权限（如：gcloud iam roles update <自定义角色> --project=%s --add-permissions=compute.disks.list）", detail, project)
		}
		chk.Status = cloud.CheckStatusFailed
		chk.Message = msg
		report.Unverified = slices.DeleteFunc(slices.Clone(report.Unverified), func(c string) bool {
			return c == "compute.disks.list"
		})
		report.OK = false
		if report.ErrorMessage == "" {
			report.ErrorMessage = msg
		}
	}
}

func stripComputePrefix(raw string) string {
	s := strings.TrimSpace(raw)
	if idx := strings.Index(s, "/compute/v1/"); idx >= 0 {
		s = s[idx+len("/compute/v1/"):]
	}
	return strings.Trim(s, "/")
}

func parseNetworkRef(raw, defaultProject string) (project, name string, isDefault bool, err error) {
	s := stripComputePrefix(raw)
	if s == "" || s == "default" || s == defaultNetwork {
		return defaultProject, "default", true, nil
	}
	if !strings.Contains(s, "/") {
		return defaultProject, s, s == "default", nil
	}
	parts := strings.Split(s, "/")
	switch {
	case len(parts) == 3 && parts[0] == "global" && parts[1] == "networks" && parts[2] != "":
		return defaultProject, parts[2], parts[2] == "default", nil
	case len(parts) == 5 && parts[0] == "projects" && parts[1] != "" && parts[2] == "global" && parts[3] == "networks" && parts[4] != "":
		return parts[1], parts[4], parts[1] == defaultProject && parts[4] == "default", nil
	default:
		return "", "", false, &cloud.CloudError{
			Kind:    cloud.ErrInvalidConfig,
			Message: fmt.Sprintf("GCP network 路径格式无效：%q，需要 global/networks/<name> 或 projects/<project>/global/networks/<name>", raw),
		}
	}
}

func parseSubnetworkRef(raw, defaultProject string) (project, region, name string, bare bool, err error) {
	s := stripComputePrefix(raw)
	if s == "" {
		return "", "", "", false, nil
	}
	if !strings.Contains(s, "/") {
		return defaultProject, "", s, true, nil
	}
	parts := strings.Split(s, "/")
	switch {
	case len(parts) == 4 && parts[0] == "regions" && parts[1] != "" && parts[2] == "subnetworks" && parts[3] != "":
		return defaultProject, parts[1], parts[3], false, nil
	case len(parts) == 6 && parts[0] == "projects" && parts[1] != "" && parts[2] == "regions" && parts[3] != "" && parts[4] == "subnetworks" && parts[5] != "":
		return parts[1], parts[3], parts[5], false, nil
	default:
		return "", "", "", false, &cloud.CloudError{
			Kind:    cloud.ErrInvalidConfig,
			Message: fmt.Sprintf("GCP subnetwork 路径格式无效：%q，需要 regions/<region>/subnetworks/<name> 或 projects/<project>/regions/<region>/subnetworks/<name>", raw),
		}
	}
}
