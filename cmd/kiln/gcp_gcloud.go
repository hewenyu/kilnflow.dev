package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strings"
)

const (
	sourceFlag            = "flag"
	sourceGcloudConfig    = "gcloud_config"
	sourceGcloudDiscovery = "gcloud_discovery"
	sourceDefault         = "default"

	prereqOK         = "ok"
	prereqMissing    = "missing"
	prereqUnverified = "unverified"
	prereqBlocked    = "blocked"

	defaultGCPNetworkRef = "global/networks/default"
	defaultGCPClusterTag = "kiln"
	defaultGCPMaxInst    = int32(5)
	wifRoleName          = "roles/iam.workloadIdentityUser"
)

var (
	reBearerToken  = regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._\-/+~=]+`)
	reGoogleAccess = regexp.MustCompile(`ya29\.[A-Za-z0-9._\-]+`)
	reGoogleRef    = regexp.MustCompile(`1//[A-Za-z0-9._\-]+`)
	rePrivateKey   = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	reJSONSecret   = regexp.MustCompile(`"(refresh_token|private_key|access_token|id_token|client_secret)"\s*:\s*"[^"]*"`)
)

type gcloudRunner interface {
	Run(ctx context.Context, args ...string) ([]byte, error)
}

type execGcloudRunner struct{}

func (execGcloudRunner) Run(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "gcloud", args...) //nolint:gosec // G702：固定调用本机 gcloud 二进制并传参数数组，不经过 shell
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		return nil, &gcloudExecError{
			Args:   args,
			Stderr: redactGcloudText(strings.TrimSpace(stderr.String())),
			Cause:  err,
		}
	}
	return stdout.Bytes(), nil
}

type gcloudExecError struct {
	Args   []string
	Stderr string
	Cause  error
}

func (e *gcloudExecError) Error() string {
	if e.Stderr != "" {
		return "gcloud 执行失败：" + e.Stderr
	}
	return fmt.Sprintf("gcloud 执行失败：%v", e.Cause)
}

func (e *gcloudExecError) Unwrap() error { return e.Cause }

func redactGcloudText(s string, extraSecrets ...string) string {
	s = rePrivateKey.ReplaceAllString(s, "[REDACTED_PRIVATE_KEY]")
	s = reJSONSecret.ReplaceAllString(s, `"$1":"[REDACTED]"`)
	s = reBearerToken.ReplaceAllString(s, "${1}[REDACTED]")
	s = reGoogleAccess.ReplaceAllString(s, "[REDACTED_TOKEN]")
	s = reGoogleRef.ReplaceAllString(s, "[REDACTED_REFRESH_TOKEN]")
	for _, secret := range extraSecrets {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "[REDACTED]")
		}
	}
	return s
}

func isGcloudPermissionErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "permission_denied") ||
		strings.Contains(msg, "permission denied") ||
		strings.Contains(msg, "403") ||
		strings.Contains(msg, "does not have permission") ||
		strings.Contains(msg, "forbidden")
}

func isGcloudNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not_found") ||
		strings.Contains(msg, "not found") ||
		strings.Contains(msg, "404")
}

func isGcloudAuthErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not logged in") ||
		strings.Contains(msg, "reauthentication") ||
		strings.Contains(msg, "active account") ||
		strings.Contains(msg, "gcloud auth login") ||
		strings.Contains(msg, "unauthenticated") ||
		strings.Contains(msg, "401")
}

func runGcloudJSON[T any](ctx context.Context, runner gcloudRunner, configuration string, baseArgs ...string) (T, error) {
	var zero T
	args := append([]string{}, baseArgs...)
	if configuration != "" {
		args = append(args, "--configuration", configuration)
	}
	args = append(args, "--format=json", "--quiet")
	out, err := runner.Run(ctx, args...)
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return zero, &gcpBlockError{
				Code:      "gcloud_not_found",
				Message:   "本机未找到 gcloud 命令，请先安装 Google Cloud CLI 或改用 kiln cloud provider create 显式配置",
				NextSteps: []string{"安装 gcloud CLI 后执行 gcloud auth login，再重试 kiln cloud gcp import --from-gcloud --dry-run --json"},
			}
		}
		if isGcloudAuthErr(err) {
			return zero, &gcpBlockError{
				Code:      "gcloud_auth_required",
				Message:   redactGcloudText(err.Error()),
				NextSteps: []string{"执行 gcloud auth login 完成本机管理员只读查询登录，再重试导入命令"},
				Retryable: true,
			}
		}
		return zero, err
	}
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) == 0 {
		return zero, nil
	}
	var parsed T
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		return zero, fmt.Errorf("解析 gcloud JSON 输出失败：%w", err)
	}
	return parsed, nil
}

type gcpBlockError struct {
	Code       string
	Message    string
	Candidates []string
	NextSteps  []string
	Retryable  bool
}

func (e *gcpBlockError) Error() string { return e.Message }

type gcloudConfigOutput struct {
	Core struct {
		Account string `json:"account"`
		Project string `json:"project"`
	} `json:"core"`
	Compute struct {
		Region string `json:"region"`
		Zone   string `json:"zone"`
	} `json:"compute"`
}

type gcloudProject struct {
	ProjectID      string `json:"projectId"`
	ProjectNumber  string `json:"projectNumber"`
	LifecycleState string `json:"lifecycleState"`
}

type gcloudNetwork struct {
	Name                  string   `json:"name"`
	AutoCreateSubnetworks bool     `json:"autoCreateSubnetworks"`
	SelfLink              string   `json:"selfLink"`
	Subnetworks           []string `json:"subnetworks"`
}

type gcloudSubnetwork struct {
	Name     string `json:"name"`
	Network  string `json:"network"`
	Region   string `json:"region"`
	SelfLink string `json:"selfLink"`
}

type gcloudServiceAccount struct {
	Email       string `json:"email"`
	DisplayName string `json:"displayName"`
	Disabled    bool   `json:"disabled"`
}

type gcloudEnabledService struct {
	Name   string `json:"name"`
	State  string `json:"state"`
	Config struct {
		Name string `json:"name"`
	} `json:"config"`
}

type gcloudWIFPool struct {
	Name  string `json:"name"`
	State string `json:"state"`
}

type gcloudWIFProvider struct {
	Name  string `json:"name"`
	State string `json:"state"`
	OIDC  *struct {
		IssuerURI        string   `json:"issuerUri"`
		AllowedAudiences []string `json:"allowedAudiences"`
	} `json:"oidc"`
}

type gcloudIAMPolicy struct {
	Bindings []struct {
		Role    string   `json:"role"`
		Members []string `json:"members"`
	} `json:"bindings"`
}

func maskEmail(email string) string {
	email = strings.TrimSpace(email)
	local, domain, ok := strings.Cut(email, "@")
	if !ok || local == "" || domain == "" {
		return ""
	}
	if len(local) <= 2 {
		return local[:1] + "***@" + domain
	}
	return local[:2] + "***@" + domain
}

func lastSegment(s string) string {
	s = strings.TrimRight(strings.TrimSpace(s), "/")
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		return s[idx+1:]
	}
	return s
}

func zoneToRegion(zone string) string {
	zone = strings.TrimSpace(zone)
	idx := strings.LastIndex(zone, "-")
	if idx <= 0 || idx >= len(zone)-1 {
		return ""
	}
	return zone[:idx]
}

func stripComputeSelfLink(raw string) string {
	s := strings.TrimSpace(raw)
	if idx := strings.Index(s, "/compute/v1/"); idx >= 0 {
		s = s[idx+len("/compute/v1/"):]
	}
	return strings.Trim(s, "/")
}

func normalizeNetworkRef(raw, defaultProject string) (project, name, canonical string, err error) {
	s := stripComputeSelfLink(raw)
	if s == "" || s == "default" || s == defaultGCPNetworkRef {
		return defaultProject, "default", defaultGCPNetworkRef, nil
	}
	if !strings.Contains(s, "/") {
		return defaultProject, s, "global/networks/" + s, nil
	}
	parts := strings.Split(s, "/")
	switch {
	case len(parts) == 3 && parts[0] == "global" && parts[1] == "networks" && parts[2] != "":
		return defaultProject, parts[2], "global/networks/" + parts[2], nil
	case len(parts) == 5 && parts[0] == "projects" && parts[1] != "" && parts[2] == "global" && parts[3] == "networks" && parts[4] != "":
		canon := "projects/" + parts[1] + "/global/networks/" + parts[4]
		if parts[1] == defaultProject {
			canon = "global/networks/" + parts[4]
		}
		return parts[1], parts[4], canon, nil
	default:
		return "", "", "", fmt.Errorf("无效的 --network 格式 %q，支持网络名称、global/networks/<name> 或 projects/<project>/global/networks/<name>", raw)
	}
}

func normalizeSubnetworkRef(raw, defaultProject string) (project, region, name, canonical string, bare bool, err error) {
	s := stripComputeSelfLink(raw)
	if s == "" {
		return "", "", "", "", false, nil
	}
	if !strings.Contains(s, "/") {
		return defaultProject, "", s, s, true, nil
	}
	parts := strings.Split(s, "/")
	switch {
	case len(parts) == 4 && parts[0] == "regions" && parts[1] != "" && parts[2] == "subnetworks" && parts[3] != "":
		return defaultProject, parts[1], parts[3], "regions/" + parts[1] + "/subnetworks/" + parts[3], false, nil
	case len(parts) == 6 && parts[0] == "projects" && parts[1] != "" && parts[2] == "regions" && parts[3] != "" && parts[4] == "subnetworks" && parts[5] != "":
		canon := "projects/" + parts[1] + "/regions/" + parts[3] + "/subnetworks/" + parts[5]
		if parts[1] == defaultProject {
			canon = "regions/" + parts[3] + "/subnetworks/" + parts[5]
		}
		return parts[1], parts[3], parts[5], canon, false, nil
	default:
		return "", "", "", "", false, fmt.Errorf("无效的 --subnet 格式 %q，支持子网名称、regions/<region>/subnetworks/<name> 或 projects/<project>/regions/<region>/subnetworks/<name>", raw)
	}
}

func isDefaultOrManagedSA(email string) bool {
	lower := strings.ToLower(strings.TrimSpace(email))
	_, domain, ok := strings.Cut(lower, "@")
	if !ok {
		return true
	}
	if strings.HasSuffix(lower, "-compute@developer.gserviceaccount.com") ||
		domain == "appspot.gserviceaccount.com" ||
		domain == "cloudservices.gserviceaccount.com" ||
		domain == "cloudbuild.gserviceaccount.com" ||
		domain == "containerregistry.iam.gserviceaccount.com" ||
		domain == "developer.gserviceaccount.com" {
		return true
	}
	if strings.HasPrefix(domain, "gcp-sa-") ||
		strings.HasSuffix(domain, "-system.iam.gserviceaccount.com") ||
		strings.HasSuffix(domain, "-robot.iam.gserviceaccount.com") {
		return true
	}
	return false
}

type parsedSubnet struct {
	Project     string
	Region      string
	Name        string
	Canonical   string
	NetProject  string
	NetName     string
	NetCanon    string
	IsDefault   bool
	CandidateOp string
}

func parseDiscoveredSubnets(raw []gcloudSubnetwork, projectID string) []parsedSubnet {
	out := make([]parsedSubnet, 0, len(raw))
	for _, item := range raw {
		region := lastSegment(item.Region)
		subProj := projectID
		subName := strings.TrimSpace(item.Name)
		subCanon := ""
		if item.SelfLink != "" {
			if p, r, n, c, bare, err := normalizeSubnetworkRef(item.SelfLink, projectID); err == nil && !bare {
				subProj, region, subName, subCanon = p, r, n, c
			}
		}
		if subCanon == "" && region != "" && subName != "" {
			subCanon = "regions/" + region + "/subnetworks/" + subName
		}
		if subName == "" || region == "" {
			continue
		}
		netProj, netName, netCanon, err := normalizeNetworkRef(item.Network, projectID)
		if err != nil {
			netProj, netName, netCanon = projectID, "default", defaultGCPNetworkRef
		}
		isDef := netName == "default" && netProj == projectID
		out = append(out, parsedSubnet{
			Project:     subProj,
			Region:      region,
			Name:        subName,
			Canonical:   subCanon,
			NetProject:  netProj,
			NetName:     netName,
			NetCanon:    netCanon,
			IsDefault:   isDef,
			CandidateOp: fmt.Sprintf("--region %s --network %s --subnet %s", region, netCanon, subCanon),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CandidateOp < out[j].CandidateOp
	})
	return out
}

func subnetCandidates(subs []parsedSubnet) []string {
	out := make([]string, 0, len(subs))
	for _, s := range subs {
		if !slices.Contains(out, s.CandidateOp) {
			out = append(out, s.CandidateOp)
		}
	}
	return out
}

func uniqueRegions(subs []parsedSubnet) []string {
	var out []string
	for _, s := range subs {
		if s.Region != "" && !slices.Contains(out, s.Region) {
			out = append(out, s.Region)
		}
	}
	sort.Strings(out)
	return out
}

type networkResolution struct {
	Region     gcpFieldValue
	Zone       gcpFieldValue
	Network    gcpFieldValue
	Subnetwork gcpFieldValue
}

func resolveNetworkAndSubnet(
	opts *gcpImportOptions,
	projectID string,
	cfgRegion, cfgZone string,
	networks []gcloudNetwork,
	rawSubnets []gcloudSubnetwork,
	listedSubnets bool,
) (networkResolution, *gcpBlockError) {
	res := networkResolution{}

	if opts.zone != "" && zoneToRegion(opts.zone) == "" {
		return res, &gcpBlockError{
			Code:      "invalid_zone",
			Message:   fmt.Sprintf("无效的 --zone 格式 %q，期望类似 asia-east1-b", opts.zone),
			NextSteps: []string{"请传入有效的 GCP 可用区名称（如 --zone asia-east1-b）"},
		}
	}
	if opts.region != "" && opts.zone != "" && zoneToRegion(opts.zone) != opts.region {
		return res, &gcpBlockError{
			Code:       "region_zone_conflict",
			Message:    fmt.Sprintf("显式指定的 --region %s 与 --zone %s 所属区域不一致", opts.region, opts.zone),
			Candidates: []string{"--region " + zoneToRegion(opts.zone), "--region " + opts.region},
			NextSteps:  []string{"修正 --region 与 --zone 使其归属同一区域，或仅指定 --region"},
		}
	}

	switch {
	case opts.region != "":
		res.Region = gcpFieldValue{Value: opts.region, Source: sourceFlag}
	case opts.zone != "":
		res.Region = gcpFieldValue{Value: zoneToRegion(opts.zone), Source: sourceFlag}
	case cfgRegion != "":
		res.Region = gcpFieldValue{Value: cfgRegion, Source: sourceGcloudConfig}
	case cfgZone != "":
		res.Region = gcpFieldValue{Value: zoneToRegion(cfgZone), Source: sourceGcloudConfig}
	}

	switch {
	case opts.zone != "":
		res.Zone = gcpFieldValue{Value: opts.zone, Source: sourceFlag}
	case cfgZone != "" && (res.Region.Value == "" || zoneToRegion(cfgZone) == res.Region.Value):
		res.Zone = gcpFieldValue{Value: cfgZone, Source: sourceGcloudConfig}
	}

	subnets := parseDiscoveredSubnets(rawSubnets, projectID)

	if opts.subnet != "" {
		return resolveExplicitSubnet(opts, projectID, res, subnets, listedSubnets)
	}
	if opts.network != "" {
		return resolveExplicitNetwork(opts, projectID, res, networks, subnets)
	}
	return resolveDiscoveredNetwork(projectID, res, networks, subnets)
}

func matchExplicitSubnet(
	opts *gcpImportOptions,
	projectID string,
	res networkResolution,
	subnets []parsedSubnet,
	listedSubnets bool,
) (chosen *parsedSubnet, subRegion, subCanon string, block *gcpBlockError) {
	subProj, region, subName, canon, bare, err := normalizeSubnetworkRef(opts.subnet, projectID)
	if err != nil {
		return nil, "", "", &gcpBlockError{Code: "invalid_subnetwork", Message: err.Error()}
	}
	explicitRegion := opts.region
	if explicitRegion == "" && res.Region.Source == sourceFlag {
		explicitRegion = res.Region.Value
	}
	var matched []parsedSubnet
	for _, s := range subnets {
		if bare {
			if s.Name == subName && (explicitRegion == "" || s.Region == explicitRegion) {
				matched = append(matched, s)
			}
			continue
		}
		if s.Canonical == canon || (s.Project == subProj && s.Region == region && s.Name == subName) {
			matched = append(matched, s)
		}
	}
	if len(matched) > 1 {
		cands := subnetCandidates(matched)
		return nil, "", "", &gcpBlockError{
			Code:       "ambiguous_subnet",
			Message:    fmt.Sprintf("子网名 %q 命中多个区域，请指定完整子网路径或同时传 --region", opts.subnet),
			Candidates: cands,
			NextSteps:  []string{"选择候选项后重试：kiln cloud gcp import --from-gcloud --dry-run --json " + cands[0]},
		}
	}
	if len(matched) == 1 {
		return &matched[0], matched[0].Region, matched[0].Canonical, nil
	}
	if !bare {
		if listedSubnets && subProj == projectID && len(subnets) > 0 {
			return nil, "", "", &gcpBlockError{
				Code:       "subnet_not_found",
				Message:    fmt.Sprintf("项目 %s 中未找到子网 %q", projectID, canon),
				Candidates: subnetCandidates(subnets),
				NextSteps:  []string{"从候选项中选择已存在的子网，或检查 Shared VPC 宿主项目路径 projects/<host-project>/regions/<region>/subnetworks/<name>"},
			}
		}
		return nil, region, canon, nil
	}
	if listedSubnets && len(subnets) > 0 {
		return nil, "", "", &gcpBlockError{
			Code:       "subnet_not_found",
			Message:    fmt.Sprintf("项目 %s 中未找到名为 %q 的子网", projectID, opts.subnet),
			Candidates: subnetCandidates(subnets),
			NextSteps:  []string{"从候选项中选择子网或传入完整路径 regions/<region>/subnetworks/<name>"},
		}
	}
	if res.Region.Value == "" {
		return nil, "", "", &gcpBlockError{
			Code:      "missing_region",
			Message:   fmt.Sprintf("子网 %q 未包含区域前缀且未确定区域", opts.subnet),
			NextSteps: []string{"补充 --region <region> 或使用 --subnet regions/<region>/subnetworks/" + opts.subnet},
		}
	}
	return nil, res.Region.Value, "regions/" + res.Region.Value + "/subnetworks/" + subName, nil
}

func resolveExplicitSubnet(
	opts *gcpImportOptions,
	projectID string,
	res networkResolution,
	subnets []parsedSubnet,
	listedSubnets bool,
) (networkResolution, *gcpBlockError) {
	chosen, subRegion, subCanon, block := matchExplicitSubnet(opts, projectID, res, subnets, listedSubnets)
	if block != nil {
		return res, block
	}

	if subRegion != "" && res.Region.Value != "" && subRegion != res.Region.Value {
		if opts.region != "" || opts.zone != "" {
			return res, &gcpBlockError{
				Code:       "region_subnet_conflict",
				Message:    fmt.Sprintf("显式指定的区域 %s 与子网 %s 所属区域 %s 冲突", res.Region.Value, subCanon, subRegion),
				Candidates: []string{fmt.Sprintf("--region %s --subnet %s", subRegion, subCanon)},
				NextSteps:  []string{fmt.Sprintf("使用子网所在区域重试：kiln cloud gcp import --from-gcloud --dry-run --json --region %s --subnet %s", subRegion, subCanon)},
			}
		}
		res.Region = gcpFieldValue{Value: subRegion, Source: sourceFlag}
		if res.Zone.Source == sourceGcloudConfig && zoneToRegion(res.Zone.Value) != subRegion {
			res.Zone = gcpFieldValue{}
		}
	} else if res.Region.Value == "" && subRegion != "" {
		res.Region = gcpFieldValue{Value: subRegion, Source: sourceFlag}
	}

	res.Subnetwork = gcpFieldValue{Value: subCanon, Source: sourceFlag}
	switch {
	case opts.network != "":
		_, _, netCanon, nerr := normalizeNetworkRef(opts.network, projectID)
		if nerr != nil {
			return res, &gcpBlockError{Code: "invalid_network", Message: nerr.Error()}
		}
		if chosen != nil && chosen.NetCanon != netCanon {
			return res, &gcpBlockError{
				Code:       "network_subnet_conflict",
				Message:    fmt.Sprintf("子网 %s 归属于网络 %s，与显式指定的 --network %s 冲突", subCanon, chosen.NetCanon, netCanon),
				Candidates: []string{chosen.CandidateOp},
				NextSteps:  []string{"修正网络参数后重试：kiln cloud gcp import --from-gcloud --dry-run --json " + chosen.CandidateOp},
			}
		}
		res.Network = gcpFieldValue{Value: netCanon, Source: sourceFlag}
	case chosen != nil:
		res.Network = gcpFieldValue{Value: chosen.NetCanon, Source: sourceGcloudDiscovery}
	default:
		res.Network = gcpFieldValue{Value: defaultGCPNetworkRef, Source: sourceDefault}
	}
	return res, nil
}

func resolveExplicitNetwork(
	opts *gcpImportOptions,
	projectID string,
	res networkResolution,
	networks []gcloudNetwork,
	subnets []parsedSubnet,
) (networkResolution, *gcpBlockError) {
	_, netName, netCanon, err := normalizeNetworkRef(opts.network, projectID)
	if err != nil {
		return res, &gcpBlockError{Code: "invalid_network", Message: err.Error()}
	}
	res.Network = gcpFieldValue{Value: netCanon, Source: sourceFlag}

	var netSubs []parsedSubnet
	for _, s := range subnets {
		if s.NetCanon == netCanon || s.NetName == netName {
			netSubs = append(netSubs, s)
		}
	}
	if len(netSubs) == 0 {
		if netName != "default" {
			autoCreate := false
			for _, n := range networks {
				if n.Name == netName && n.AutoCreateSubnetworks {
					autoCreate = true
				}
			}
			if !autoCreate && len(networks) > 0 {
				return res, &gcpBlockError{
					Code:      "subnet_not_found",
					Message:   fmt.Sprintf("自定义 VPC %s 下未发现可用子网，请先创建子网或显式传入 --subnet", netCanon),
					NextSteps: []string{"通过 --subnet regions/<region>/subnetworks/<name> 显式指定子网"},
				}
			}
		}
		return res, nil
	}

	return pickSubnetFromPool(res, netSubs, "网络 "+netCanon)
}

func resolveDiscoveredNetwork(
	projectID string,
	res networkResolution,
	networks []gcloudNetwork,
	subnets []parsedSubnet,
) (networkResolution, *gcpBlockError) {
	var customSubnets []parsedSubnet
	var defaultSubnets []parsedSubnet
	for _, s := range subnets {
		if s.IsDefault {
			defaultSubnets = append(defaultSubnets, s)
		} else {
			customSubnets = append(customSubnets, s)
		}
	}

	if len(customSubnets) > 0 {
		picked, block := pickSubnetFromPool(res, customSubnets, "项目专用 VPC 子网")
		if block != nil {
			return res, block
		}
		return picked, nil
	}

	var customNets []gcloudNetwork
	for _, n := range networks {
		if n.Name != "" && n.Name != "default" {
			customNets = append(customNets, n)
		}
	}
	if len(customNets) > 0 {
		cands := make([]string, 0, len(customNets))
		for _, n := range customNets {
			cands = append(cands, "--network global/networks/"+n.Name)
		}
		sort.Strings(cands)
		if len(customNets) == 1 && customNets[0].AutoCreateSubnetworks {
			res.Network = gcpFieldValue{Value: "global/networks/" + customNets[0].Name, Source: sourceGcloudDiscovery}
			return res, nil
		}
		return res, &gcpBlockError{
			Code:       "ambiguous_network",
			Message:    fmt.Sprintf("项目 %s 存在自定义 VPC 但未发现对应子网，避免误选 default 网络", projectID),
			Candidates: cands,
			NextSteps:  []string{"请显式指定 --network 与 --subnet，或若确认使用默认网络请显式传 --network default"},
		}
	}

	res.Network = gcpFieldValue{Value: defaultGCPNetworkRef, Source: sourceDefault}
	if res.Region.Value != "" {
		for _, s := range defaultSubnets {
			if s.Region == res.Region.Value {
				res.Subnetwork = gcpFieldValue{Value: s.Canonical, Source: sourceGcloudDiscovery}
				break
			}
		}
	}
	return res, nil
}

func pickSubnetFromPool(res networkResolution, pool []parsedSubnet, label string) (networkResolution, *gcpBlockError) {
	if res.Region.Value != "" {
		var inRegion []parsedSubnet
		for _, s := range pool {
			if s.Region == res.Region.Value {
				inRegion = append(inRegion, s)
			}
		}
		if len(inRegion) == 0 {
			cands := subnetCandidates(pool)
			regions := uniqueRegions(pool)
			return res, &gcpBlockError{
				Code: "region_subnet_conflict",
				Message: fmt.Sprintf("活动默认区域 %s（来源：%s）与%s所在区域（%s）冲突，已阻止回退至 default 网络",
					res.Region.Value, res.Region.Source, label, strings.Join(regions, ", ")),
				Candidates: cands,
				NextSteps: []string{
					"按目标子网所在区域显式重试：kiln cloud gcp import --from-gcloud --dry-run --json " + cands[0],
				},
			}
		}
		if len(inRegion) > 1 {
			cands := subnetCandidates(inRegion)
			return res, &gcpBlockError{
				Code:       "ambiguous_subnet",
				Message:    fmt.Sprintf("区域 %s 内发现 %d 个候选子网，需要显式选择", res.Region.Value, len(inRegion)),
				Candidates: cands,
				NextSteps:  []string{"选择目标子网后重试：kiln cloud gcp import --from-gcloud --dry-run --json " + cands[0]},
			}
		}
		chosen := inRegion[0]
		if res.Network.Value == "" {
			res.Network = gcpFieldValue{Value: chosen.NetCanon, Source: sourceGcloudDiscovery}
		}
		res.Subnetwork = gcpFieldValue{Value: chosen.Canonical, Source: sourceGcloudDiscovery}
		return res, nil
	}

	if len(pool) > 1 {
		cands := subnetCandidates(pool)
		return res, &gcpBlockError{
			Code:       "ambiguous_subnet",
			Message:    fmt.Sprintf("发现 %d 个候选子网且未确定区域，需要显式指定 --region 与 --subnet", len(pool)),
			Candidates: cands,
			NextSteps:  []string{"选择目标子网后重试：kiln cloud gcp import --from-gcloud --dry-run --json " + cands[0]},
		}
	}
	chosen := pool[0]
	res.Region = gcpFieldValue{Value: chosen.Region, Source: sourceGcloudDiscovery}
	if res.Network.Value == "" {
		res.Network = gcpFieldValue{Value: chosen.NetCanon, Source: sourceGcloudDiscovery}
	}
	res.Subnetwork = gcpFieldValue{Value: chosen.Canonical, Source: sourceGcloudDiscovery}
	return res, nil
}

func resolveServiceAccount(
	explicitSA string,
	projectID string,
	discovered []gcloudServiceAccount,
) (gcpFieldValue, *gcpBlockError) {
	if explicitSA != "" {
		if isDefaultOrManagedSA(explicitSA) {
			return gcpFieldValue{}, &gcpBlockError{
				Code:    "default_service_account_forbidden",
				Message: fmt.Sprintf("禁止使用默认或 Google 托管服务账号 %s 作为 Kiln 控制面身份，请改用专用最小权限服务账号", explicitSA),
				NextSteps: []string{
					fmt.Sprintf("gcloud iam service-accounts create kiln-autoscale --project=%s --display-name=\"Kiln Autoscale\"", projectID),
				},
			}
		}
		return gcpFieldValue{Value: explicitSA, Source: sourceFlag}, nil
	}

	var custom []string
	for _, sa := range discovered {
		if sa.Disabled || strings.TrimSpace(sa.Email) == "" {
			continue
		}
		if isDefaultOrManagedSA(sa.Email) {
			continue
		}
		custom = append(custom, strings.TrimSpace(sa.Email))
	}
	sort.Strings(custom)

	switch len(custom) {
	case 0:
		return gcpFieldValue{}, &gcpBlockError{
			Code:    "service_account_not_found",
			Message: fmt.Sprintf("项目 %s 中未发现可用的专用自定义服务账号（已自动排除默认 Compute/App Engine 高权限账号）", projectID),
			NextSteps: []string{
				fmt.Sprintf("创建专用最小权限服务账号：gcloud iam service-accounts create kiln-autoscale --project=%s --display-name=\"Kiln Autoscale\"", projectID),
				"为该账号授予最小 Compute 权限后重试，或用 --service-account <EMAIL> 显式指定",
			},
		}
	case 1:
		return gcpFieldValue{Value: custom[0], Source: sourceGcloudDiscovery}, nil
	default:
		cands := make([]string, 0, len(custom))
		for _, email := range custom {
			cands = append(cands, "--service-account "+email)
		}
		return gcpFieldValue{}, &gcpBlockError{
			Code:       "ambiguous_service_account",
			Message:    fmt.Sprintf("项目 %s 中发现 %d 个自定义服务账号，请显式指定 Kiln 控制面专用服务账号", projectID, len(custom)),
			Candidates: cands,
			NextSteps:  []string{"指定专用服务账号后重试：kiln cloud gcp import --from-gcloud --dry-run --json " + cands[0]},
		}
	}
}

type parsedWIFAudience struct {
	ProjectNumber string
	PoolID        string
	ProviderID    string
	Canonical     string
}

func parseWIFAudience(raw string) (parsedWIFAudience, error) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "//iam.googleapis.com/")
	s = strings.TrimPrefix(s, "/")
	parts := strings.Split(s, "/")
	if len(parts) != 8 ||
		parts[0] != "projects" || parts[1] == "" ||
		parts[2] != "locations" || parts[3] != "global" ||
		parts[4] != "workloadIdentityPools" || parts[5] == "" ||
		parts[6] != "providers" || parts[7] == "" {
		return parsedWIFAudience{}, fmt.Errorf("无效的 --wif-audience %q，需要 //iam.googleapis.com/projects/<PROJECT_NUMBER>/locations/global/workloadIdentityPools/<POOL>/providers/<PROVIDER>", raw)
	}
	return parsedWIFAudience{
		ProjectNumber: parts[1],
		PoolID:        parts[5],
		ProviderID:    parts[7],
		Canonical:     "//iam.googleapis.com/" + s,
	}, nil
}

func wifSetupNextSteps(projectID, projectNumber, issuerURI, poolID, providerID, saEmail, wifSubject string) []string {
	pool := cmp.Or(poolID, "kiln")
	prov := cmp.Or(providerID, "kiln-oidc")
	projNum := cmp.Or(projectNumber, "<PROJECT_NUMBER>")
	sa := cmp.Or(saEmail, "<SERVICE_ACCOUNT_EMAIL>")
	principal := fmt.Sprintf("principal://iam.googleapis.com/projects/%s/locations/global/workloadIdentityPools/%s/subject/%s", projNum, pool, wifSubject)
	steps := []string{
		fmt.Sprintf("创建 WIF Pool：gcloud iam workload-identity-pools create %s --location=global --project=%s --display-name=\"Kiln CI\"", pool, projectID),
		fmt.Sprintf("创建 OIDC Provider：gcloud iam workload-identity-pools providers create-oidc %s --location=global --workload-identity-pool=%s --project=%s --issuer-uri=%q --attribute-mapping=\"google.subject=assertion.sub\"", prov, pool, projectID, issuerURI),
		fmt.Sprintf("若 WAF/防火墙拦截回源 JWKS，可导出静态公钥离线验签：kiln cloud oidc jwks > kiln-jwks.json && gcloud iam workload-identity-pools providers create-oidc %s --location=global --workload-identity-pool=%s --project=%s --issuer-uri=%q --jwk-json-path=kiln-jwks.json --attribute-mapping=\"google.subject=assertion.sub\"", prov, pool, projectID, issuerURI),
		fmt.Sprintf("绑定最小权限服务账号：gcloud iam service-accounts add-iam-policy-binding %s --project=%s --role=%s --member=%q", sa, projectID, wifRoleName, principal),
	}
	return steps
}

func wifBindingNextStep(projectID, projectNumber, poolID, saEmail, wifSubject string) string {
	pool := cmp.Or(poolID, "kiln")
	projNum := cmp.Or(projectNumber, "<PROJECT_NUMBER>")
	principal := fmt.Sprintf("principal://iam.googleapis.com/projects/%s/locations/global/workloadIdentityPools/%s/subject/%s", projNum, pool, wifSubject)
	return fmt.Sprintf("绑定 WIF 身份到专用服务账号：gcloud iam service-accounts add-iam-policy-binding %s --project=%s --role=%s --member=%q", saEmail, projectID, wifRoleName, principal)
}

func checkEnabledAPIs(
	ctx context.Context,
	runner gcloudRunner,
	configuration, projectID, authMode string,
) (gcpImportPrereqCheck, *gcpBlockError) {
	required := []string{"compute.googleapis.com"}
	if authMode == "wif_oidc" {
		required = append(required, "iamcredentials.googleapis.com", "sts.googleapis.com")
	}
	services, err := runGcloudJSON[[]gcloudEnabledService](ctx, runner, configuration,
		"services", "list", "--enabled", "--project", projectID)
	if err != nil {
		if be, ok := errors.AsType[*gcpBlockError](err); ok {
			return gcpImportPrereqCheck{Name: "gcp.apis", Status: prereqBlocked, Message: be.Message}, be
		}
		return gcpImportPrereqCheck{
			Name:    "gcp.apis",
			Status:  prereqUnverified,
			Message: fmt.Sprintf("本机无权查询已启用服务（%s），将交由远端探测验证", redactGcloudText(err.Error())),
		}, nil
	}
	enabled := make(map[string]bool, len(services))
	for _, svc := range services {
		name := strings.TrimSpace(svc.Config.Name)
		if name == "" {
			name = lastSegment(svc.Name)
		}
		if name != "" && (svc.State == "" || strings.EqualFold(svc.State, "ENABLED")) {
			enabled[name] = true
		}
	}
	var missing []string
	for _, api := range required {
		if !enabled[api] {
			missing = append(missing, api)
		}
	}
	if len(missing) > 0 {
		msg := "缺少必需的已启用 GCP API：" + strings.Join(missing, ", ")
		return gcpImportPrereqCheck{Name: "gcp.apis", Status: prereqMissing, Message: msg}, &gcpBlockError{
			Code:      "missing_apis",
			Message:   msg,
			NextSteps: []string{fmt.Sprintf("启用所需 API：gcloud services enable %s --project=%s", strings.Join(missing, " "), projectID)},
		}
	}
	return gcpImportPrereqCheck{
		Name:    "gcp.apis",
		Status:  prereqOK,
		Message: "已启用所需 API：" + strings.Join(required, ", "),
	}, nil
}

func checkWIFProviderAndResolveAudience(
	ctx context.Context,
	runner gcloudRunner,
	opts *gcpImportOptions,
	projectID, projectNumber, issuerURI, saEmail, wifSubject string,
) (gcpFieldValue, parsedWIFAudience, gcpImportPrereqCheck, *gcpBlockError) {
	if opts.wifAudience != "" {
		return verifyExplicitWIFAudience(ctx, runner, opts, projectID, projectNumber, issuerURI, saEmail, wifSubject)
	}
	return discoverMatchingWIFProvider(ctx, runner, opts, projectID, projectNumber, issuerURI, saEmail, wifSubject)
}

func verifyExplicitWIFAudience(
	ctx context.Context,
	runner gcloudRunner,
	opts *gcpImportOptions,
	projectID, projectNumber, issuerURI, saEmail, wifSubject string,
) (gcpFieldValue, parsedWIFAudience, gcpImportPrereqCheck, *gcpBlockError) {
	parsed, err := parseWIFAudience(opts.wifAudience)
	if err != nil {
		return gcpFieldValue{}, parsedWIFAudience{},
			gcpImportPrereqCheck{Name: "gcp.wif.provider", Status: prereqBlocked, Message: err.Error()},
			&gcpBlockError{Code: "invalid_wif_audience", Message: err.Error()}
	}
	if parsed.ProjectNumber == projectID && projectNumber != "" {
		parsed.ProjectNumber = projectNumber
		parsed.Canonical = fmt.Sprintf("//iam.googleapis.com/projects/%s/locations/global/workloadIdentityPools/%s/providers/%s",
			projectNumber, parsed.PoolID, parsed.ProviderID)
	}
	wifProjectArg := projectID
	if parsed.ProjectNumber != "" && parsed.ProjectNumber != projectNumber && parsed.ProjectNumber != projectID {
		wifProjectArg = parsed.ProjectNumber
	}
	field := gcpFieldValue{Value: parsed.Canonical, Source: sourceFlag}
	prov, derr := runGcloudJSON[gcloudWIFProvider](ctx, runner, opts.configuration,
		"iam", "workload-identity-pools", "providers", "describe", parsed.ProviderID,
		"--workload-identity-pool", parsed.PoolID, "--location", "global", "--project", wifProjectArg)
	if derr != nil {
		if isGcloudNotFoundErr(derr) {
			msg := "指定的 WIF OIDC Provider 不存在：" + parsed.Canonical
			return field, parsed,
				gcpImportPrereqCheck{Name: "gcp.wif.provider", Status: prereqMissing, Message: msg},
				&gcpBlockError{
					Code:      "missing_wif_provider",
					Message:   msg,
					NextSteps: wifSetupNextSteps(projectID, projectNumber, issuerURI, parsed.PoolID, parsed.ProviderID, saEmail, wifSubject),
				}
		}
		return field, parsed,
			gcpImportPrereqCheck{
				Name:    "gcp.wif.provider",
				Status:  prereqUnverified,
				Message: fmt.Sprintf("无法在本地校验 WIF Provider 元信息（%s），将交由远端探测验证", redactGcloudText(derr.Error())),
			}, nil
	}
	if prov.OIDC == nil || strings.TrimRight(prov.OIDC.IssuerURI, "/") != strings.TrimRight(issuerURI, "/") {
		gotIss := ""
		if prov.OIDC != nil {
			gotIss = prov.OIDC.IssuerURI
		}
		msg := fmt.Sprintf("WIF Provider %s 的 issuerUri=%q 与 Kiln Server OIDC Issuer %q 不匹配", parsed.Canonical, gotIss, issuerURI)
		return field, parsed,
			gcpImportPrereqCheck{Name: "gcp.wif.provider", Status: prereqBlocked, Message: msg},
			&gcpBlockError{
				Code:      "wif_issuer_mismatch",
				Message:   msg,
				NextSteps: wifSetupNextSteps(projectID, projectNumber, issuerURI, parsed.PoolID, parsed.ProviderID, saEmail, wifSubject),
			}
	}
	if len(prov.OIDC.AllowedAudiences) > 0 && !slices.Contains(prov.OIDC.AllowedAudiences, parsed.Canonical) {
		msg := fmt.Sprintf("WIF Provider %s 的 allowedAudiences 未包含 %s", parsed.Canonical, parsed.Canonical)
		return field, parsed,
			gcpImportPrereqCheck{Name: "gcp.wif.provider", Status: prereqBlocked, Message: msg},
			&gcpBlockError{
				Code:      "wif_audience_not_allowed",
				Message:   msg,
				NextSteps: []string{fmt.Sprintf("在 WIF Provider %s 的 allowed-audiences 中加入 %s（或清空 allowed-audiences 使用默认 audience）", parsed.ProviderID, parsed.Canonical)},
			}
	}
	return field, parsed,
		gcpImportPrereqCheck{Name: "gcp.wif.provider", Status: prereqOK, Message: "已验证 WIF OIDC Provider：" + parsed.Canonical}, nil
}

func discoverMatchingWIFProvider(
	ctx context.Context,
	runner gcloudRunner,
	opts *gcpImportOptions,
	projectID, projectNumber, issuerURI, saEmail, wifSubject string,
) (gcpFieldValue, parsedWIFAudience, gcpImportPrereqCheck, *gcpBlockError) {
	pools, err := runGcloudJSON[[]gcloudWIFPool](ctx, runner, opts.configuration,
		"iam", "workload-identity-pools", "list", "--location", "global", "--project", projectID)
	if err != nil {
		if be, ok := errors.AsType[*gcpBlockError](err); ok {
			return gcpFieldValue{}, parsedWIFAudience{},
				gcpImportPrereqCheck{Name: "gcp.wif.provider", Status: prereqBlocked, Message: be.Message}, be
		}
		msg := fmt.Sprintf("无法查询项目 %s 的 WIF Pool（%s）", projectID, redactGcloudText(err.Error()))
		return gcpFieldValue{}, parsedWIFAudience{},
			gcpImportPrereqCheck{Name: "gcp.wif.provider", Status: prereqUnverified, Message: msg},
			&gcpBlockError{
				Code:      "missing_wif_provider",
				Message:   msg + "；请显式传入 --wif-audience 或先完成 WIF 配置",
				NextSteps: wifSetupNextSteps(projectID, projectNumber, issuerURI, opts.wifPool, opts.wifProvider, saEmail, wifSubject),
			}
	}

	matched := collectMatchingWIFProviders(ctx, runner, opts, projectID, projectNumber, issuerURI, pools)
	switch len(matched) {
	case 0:
		msg := fmt.Sprintf("项目 %s 中未找到匹配 Kiln OIDC Issuer（%s）的活跃 WIF OIDC Provider", projectID, issuerURI)
		return gcpFieldValue{}, parsedWIFAudience{},
			gcpImportPrereqCheck{Name: "gcp.wif.provider", Status: prereqMissing, Message: msg},
			&gcpBlockError{
				Code:      "missing_wif_provider",
				Message:   msg,
				NextSteps: wifSetupNextSteps(projectID, projectNumber, issuerURI, opts.wifPool, opts.wifProvider, saEmail, wifSubject),
			}
	case 1:
		return gcpFieldValue{Value: matched[0].Canonical, Source: sourceGcloudDiscovery}, matched[0],
			gcpImportPrereqCheck{Name: "gcp.wif.provider", Status: prereqOK, Message: "已匹配 WIF OIDC Provider：" + matched[0].Canonical}, nil
	default:
		cands := make([]string, 0, len(matched))
		for _, m := range matched {
			cands = append(cands, "--wif-audience "+m.Canonical)
		}
		msg := fmt.Sprintf("发现 %d 个匹配 Issuer %s 的 WIF Provider，请显式选择", len(matched), issuerURI)
		return gcpFieldValue{}, parsedWIFAudience{},
			gcpImportPrereqCheck{Name: "gcp.wif.provider", Status: prereqBlocked, Message: msg},
			&gcpBlockError{
				Code:       "ambiguous_wif_provider",
				Message:    msg,
				Candidates: cands,
				NextSteps:  []string{"选择 WIF Provider 后重试：kiln cloud gcp import --from-gcloud --dry-run --json " + cands[0]},
			}
	}
}

func collectMatchingWIFProviders(
	ctx context.Context,
	runner gcloudRunner,
	opts *gcpImportOptions,
	projectID, projectNumber, issuerURI string,
	pools []gcloudWIFPool,
) []parsedWIFAudience {
	wantIss := strings.TrimRight(issuerURI, "/")
	var matched []parsedWIFAudience
	for _, pool := range pools {
		if pool.State != "" && !strings.EqualFold(pool.State, "ACTIVE") {
			continue
		}
		poolID := lastSegment(pool.Name)
		if opts.wifPool != "" && poolID != opts.wifPool {
			continue
		}
		providers, perr := runGcloudJSON[[]gcloudWIFProvider](ctx, runner, opts.configuration,
			"iam", "workload-identity-pools", "providers", "list",
			"--workload-identity-pool", poolID, "--location", "global", "--project", projectID)
		if perr != nil {
			continue
		}
		for _, prov := range providers {
			if prov.State != "" && !strings.EqualFold(prov.State, "ACTIVE") {
				continue
			}
			if prov.OIDC == nil || strings.TrimRight(prov.OIDC.IssuerURI, "/") != wantIss {
				continue
			}
			if opts.wifProvider != "" && lastSegment(prov.Name) != opts.wifProvider {
				continue
			}
			audStr := "//iam.googleapis.com/" + strings.TrimPrefix(prov.Name, "/")
			parsed, perr := parseWIFAudience(audStr)
			if perr != nil {
				continue
			}
			if parsed.ProjectNumber == projectID && projectNumber != "" {
				parsed.ProjectNumber = projectNumber
				parsed.Canonical = fmt.Sprintf("//iam.googleapis.com/projects/%s/locations/global/workloadIdentityPools/%s/providers/%s",
					projectNumber, parsed.PoolID, parsed.ProviderID)
			}
			if len(prov.OIDC.AllowedAudiences) > 0 && !slices.Contains(prov.OIDC.AllowedAudiences, parsed.Canonical) {
				continue
			}
			matched = append(matched, parsed)
		}
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].Canonical < matched[j].Canonical })
	return matched
}

func checkWIFServiceAccountBinding(
	ctx context.Context,
	runner gcloudRunner,
	configuration, projectID, saEmail string,
	wif parsedWIFAudience,
	wifSubject string,
) (gcpImportPrereqCheck, *gcpBlockError) {
	expectedPrincipal := fmt.Sprintf("principal://iam.googleapis.com/projects/%s/locations/global/workloadIdentityPools/%s/subject/%s",
		wif.ProjectNumber, wif.PoolID, wifSubject)
	wildcardPool := fmt.Sprintf("principalSet://iam.googleapis.com/projects/%s/locations/global/workloadIdentityPools/%s/*",
		wif.ProjectNumber, wif.PoolID)
	policy, err := runGcloudJSON[gcloudIAMPolicy](ctx, runner, configuration,
		"iam", "service-accounts", "get-iam-policy", saEmail, "--project", projectID)
	if err != nil {
		if be, ok := errors.AsType[*gcpBlockError](err); ok {
			return gcpImportPrereqCheck{Name: "gcp.wif.iam_binding", Status: prereqBlocked, Message: be.Message}, be
		}
		if isGcloudPermissionErr(err) {
			return gcpImportPrereqCheck{
				Name:    "gcp.wif.iam_binding",
				Status:  prereqUnverified,
				Message: "本机管理员无权读取服务账号 IAM 策略，将在远端探测阶段验证 WIF 模拟权限",
			}, nil
		}
		return gcpImportPrereqCheck{
			Name:    "gcp.wif.iam_binding",
			Status:  prereqUnverified,
			Message: fmt.Sprintf("未能读取服务账号 IAM 策略（%s），将交由远端探测验证", redactGcloudText(err.Error())),
		}, nil
	}
	for _, b := range policy.Bindings {
		if b.Role != wifRoleName {
			continue
		}
		for _, member := range b.Members {
			if member == expectedPrincipal || member == wildcardPool {
				return gcpImportPrereqCheck{
					Name:    "gcp.wif.iam_binding",
					Status:  prereqOK,
					Message: fmt.Sprintf("服务账号 %s 已绑定 %s（%s）", saEmail, wifRoleName, member),
				}, nil
			}
		}
	}
	msg := fmt.Sprintf("服务账号 %s 缺少 %s 绑定（期望成员：%s）", saEmail, wifRoleName, expectedPrincipal)
	return gcpImportPrereqCheck{Name: "gcp.wif.iam_binding", Status: prereqMissing, Message: msg}, &gcpBlockError{
		Code:      "missing_wif_iam_binding",
		Message:   msg,
		NextSteps: []string{wifBindingNextStep(projectID, wif.ProjectNumber, wif.PoolID, saEmail, wifSubject)},
	}
}

func checkSAComputeIAM(
	ctx context.Context,
	runner gcloudRunner,
	configuration, projectID, saEmail string,
) (gcpImportPrereqCheck, *gcpBlockError) {
	policy, perr := runGcloudJSON[gcloudIAMPolicy](ctx, runner, configuration,
		"projects", "get-iam-policy", projectID)
	if perr != nil {
		if be, ok := errors.AsType[*gcpBlockError](perr); ok {
			return gcpImportPrereqCheck{Name: "gcp.sa.compute_iam", Status: prereqBlocked, Message: be.Message}, be
		}
		return gcpImportPrereqCheck{
			Name:    "gcp.sa.compute_iam",
			Status:  prereqUnverified,
			Message: fmt.Sprintf("本机管理员无权读取项目 IAM 策略（%s），Compute 权限将交由远端探测验证", redactGcloudText(perr.Error())),
		}, nil
	}
	member := "serviceAccount:" + saEmail
	var roles []string
	var hasComputeRole, hasCustomRole bool
	for _, b := range policy.Bindings {
		if !slices.Contains(b.Members, member) {
			continue
		}
		roles = append(roles, b.Role)
		switch b.Role {
		case "roles/compute.instanceAdmin.v1", "roles/compute.instanceAdmin", "roles/compute.admin", "roles/editor", "roles/owner":
			hasComputeRole = true
		default:
			if (strings.HasPrefix(b.Role, "projects/") || strings.HasPrefix(b.Role, "organizations/")) &&
				strings.Contains(b.Role, "/roles/") {
				hasCustomRole = true
			}
		}
	}
	if hasComputeRole {
		return gcpImportPrereqCheck{
			Name:    "gcp.sa.compute_iam",
			Status:  prereqOK,
			Message: fmt.Sprintf("服务账号 %s 已授予 Compute 管理角色（%s）", saEmail, strings.Join(roles, ", ")),
		}, nil
	}
	if hasCustomRole {
		return gcpImportPrereqCheck{
			Name:    "gcp.sa.compute_iam",
			Status:  prereqUnverified,
			Message: fmt.Sprintf("服务账号 %s 使用自定义角色（%s），细粒度权限将由远端 testIamPermissions 验证", saEmail, strings.Join(roles, ", ")),
		}, nil
	}
	msg := fmt.Sprintf("服务账号 %s 在项目 %s 中缺少 Compute Engine 实例管理权限（当前角色：%s）",
		saEmail, projectID, cmp.Or(strings.Join(roles, ", "), "无"))
	return gcpImportPrereqCheck{Name: "gcp.sa.compute_iam", Status: prereqMissing, Message: msg}, &gcpBlockError{
		Code:    "missing_sa_permissions",
		Message: msg,
		NextSteps: []string{
			fmt.Sprintf("为专用服务账号授予最小 Compute 权限（例如 roles/compute.instanceAdmin.v1 或自定义最小角色）：gcloud projects add-iam-policy-binding %s --member=\"serviceAccount:%s\" --role=\"roles/compute.instanceAdmin.v1\"", projectID, saEmail),
		},
	}
}
