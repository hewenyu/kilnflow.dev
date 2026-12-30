package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
	"github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1/apiv1connect"
	"github.com/hewenyu/kilnflow.dev/internal/cloud/gcp"
)

const cloudGCPUsage = `用法：kiln cloud gcp <子命令> [参数] [--json]

  import --from-gcloud [--dry-run] [--configuration CFG] [--project P] [--region R] [--zone Z]
         [--network NET] [--subnet SUB] [--service-account SA] [--name NAME]
         [--cluster-tag TAG] [--max-instances N] [--wif-pool POOL] [--wif-provider PROV]
         [--wif-audience AUD] [--wif-subject SUB] [--auth-mode wif_oidc|service_account_key]
         [--credentials-file PATH|-]
                                            从本机 gcloud 只读发现 GCP 配置、校验前置条件并幂等导入云账号
`

type gcpFieldValue struct {
	Value  string `json:"value"`
	Source string `json:"source"`
}

type gcpDiscoveredJSON struct {
	Configuration         gcpFieldValue `json:"configuration"`
	GcloudAccountHint     string        `json:"gcloud_account_hint,omitempty"`
	ProjectID             gcpFieldValue `json:"project_id"`
	ProjectNumber         gcpFieldValue `json:"project_number"`
	Region                gcpFieldValue `json:"region"`
	Zone                  gcpFieldValue `json:"zone"`
	Network               gcpFieldValue `json:"network"`
	Subnetwork            gcpFieldValue `json:"subnetwork"`
	ServiceAccount        gcpFieldValue `json:"service_account"`
	VMServiceAccountEmail gcpFieldValue `json:"vm_service_account_email"`
	ProviderName          gcpFieldValue `json:"provider_name"`
	ClusterTag            gcpFieldValue `json:"cluster_tag"`
	MaxInstances          int32         `json:"max_instances"`
	AuthMode              gcpFieldValue `json:"auth_mode"`
	WIFAudience           gcpFieldValue `json:"wif_audience,omitzero"`
	WIFSubject            gcpFieldValue `json:"wif_subject,omitzero"`
	OIDCIssuerURI         string        `json:"oidc_issuer_uri,omitempty"`
	OIDCJWKSURI           string        `json:"oidc_jwks_uri,omitempty"`
	OIDCHTTPSReady        bool          `json:"oidc_https_ready,omitempty"`
	OIDCInitialized       bool          `json:"oidc_initialized,omitempty"`
	ExistingProviderID    int64         `json:"existing_provider_id,omitempty"`
	ExistingProviderName  string        `json:"existing_provider_name,omitempty"`
	CredentialsHint       string        `json:"credentials_hint,omitempty"`
}

type gcpImportDiffChange struct {
	Field  string `json:"field"`
	Before any    `json:"before"`
	After  any    `json:"after"`
}

type gcpImportDiffJSON struct {
	Action  string                `json:"action"`
	Changes []gcpImportDiffChange `json:"changes"`
}

type gcpImportPrereqCheck struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

type gcpImportVerificationJSON struct {
	OK         bool                       `json:"ok"`
	AuthMode   string                     `json:"auth_mode,omitempty"`
	Identity   string                     `json:"identity,omitempty"`
	Verified   []string                   `json:"verified"`
	Unverified []string                   `json:"unverified"`
	Checks     []cloudConnectionCheckJSON `json:"checks"`
}

type gcpImportResultJSON struct {
	OK            bool                       `json:"ok"`
	Action        string                     `json:"action"`
	DryRun        bool                       `json:"dry_run"`
	Server        string                     `json:"server"`
	Discovered    *gcpDiscoveredJSON         `json:"discovered,omitempty"`
	Diff          *gcpImportDiffJSON         `json:"diff,omitempty"`
	Prerequisites []gcpImportPrereqCheck     `json:"prerequisites"`
	Verification  *gcpImportVerificationJSON `json:"verification,omitempty"`
	Provider      *cloudProviderJSON         `json:"provider,omitempty"`
	ErrorCode     string                     `json:"error_code,omitempty"`
	Message       string                     `json:"message,omitempty"`
	Candidates    []string                   `json:"candidates,omitempty"`
	NextSteps     []string                   `json:"next_steps,omitempty"`
	Retryable     bool                       `json:"retryable"`
}

type gcpImportOptions struct {
	fromGcloud         bool
	dryRun             bool
	configuration      string
	project            string
	region             string
	zone               string
	network            string
	subnet             string
	serviceAccount     string
	name               string
	clusterTag         string
	clusterTagSet      bool
	maxInstances       int32
	maxInstancesSet    bool
	wifPool            string
	wifProvider        string
	wifAudience        string
	wifSubject         string
	authMode           string
	authModeSet        bool
	credentialsFile    string
	credentialsFileSet bool
}

func (a *app) gcloudExec() gcloudRunner {
	if a.gcloud != nil {
		return a.gcloud
	}
	return execGcloudRunner{}
}

func (a *app) cloudGCPCmd(ctx context.Context, args []string) error {
	sub, rest, err := a.splitSub(args)
	if err != nil {
		return err
	}
	if sub == "" {
		if a.jsonOutput {
			return &cliError{
				Code:       "usage_error",
				Message:    "缺少 cloud gcp 子命令",
				Candidates: []string{"import"},
				NextSteps:  []string{"运行 kiln cloud gcp --help 查看用法"},
				ExitCode:   exitUsage,
			}
		}
		fmt.Fprint(a.stderr, cloudGCPUsage)
		return &usageError{}
	}
	if isHelpArg(sub) {
		fmt.Fprint(a.stdout, cloudGCPUsage)
		return nil
	}
	switch sub {
	case "import":
		return a.cloudGCPImport(ctx, rest)
	default:
		return &cliError{
			Code:       "usage_error",
			Message:    fmt.Sprintf("未知的 cloud gcp 子命令 %q", sub),
			Candidates: []string{"import"},
			NextSteps:  []string{"运行 kiln cloud gcp --help 查看用法"},
			ExitCode:   exitUsage,
		}
	}
}

func (a *app) parseGCPImportOptions(args []string) (*gcpImportOptions, error) {
	fs := newFlags("cloud gcp import")
	fromGcloud := fs.Bool("from-gcloud", false, "从本机 gcloud 只读发现配置（必填）")
	dryRun := fs.Bool("dry-run", false, "严格只读预览目标、差异与前置条件，不写入 Server 也不触发远端写操作")
	configuration := fs.String("configuration", "", "指定本机 gcloud configuration 名称（不修改活动配置）")
	project := fs.String("project", "", "显式指定 GCP 项目 ID")
	region := fs.String("region", "", "显式指定 GCP 区域（如 asia-east1）")
	zone := fs.String("zone", "", "显式指定 GCP 可用区（如 asia-east1-b）")
	network := fs.String("network", "", "显式指定 VPC 网络名称或路径")
	subnet := fs.String("subnet", "", "显式指定子网名称或 regions/<region>/subnetworks/<name>")
	serviceAccount := fs.String("service-account", "", "显式指定 Kiln 控制面专用服务账号邮箱")
	name := fs.String("name", "", "目标 Kiln 云账号名称（默认 gcp-<project-id>）")
	clusterTag := fs.String("cluster-tag", "", "集群隔离标签（新建默认 kiln，更新未传时保留原值）")
	maxInstances := int32Flag(fs, "max-instances", defaultGCPMaxInst, "云账号最大并发实例数")
	wifPool := fs.String("wif-pool", "", "显式筛选 WIF Workload Identity Pool ID")
	wifProvider := fs.String("wif-provider", "", "显式筛选 WIF OIDC Provider ID")
	wifAudience := fs.String("wif-audience", "", "显式指定 WIF Provider 完整 audience 路径")
	wifSubject := fs.String("wif-subject", "", "显式指定 OIDC JWT subject（默认 kiln:cloud:gcp:<name>）")
	authMode := fs.String("auth-mode", gcp.AuthModeWIFOIDC, "认证模式：wif_oidc（默认无密钥）或 service_account_key")
	credsFile := fs.String("credentials-file", "", "服务账号密钥 JSON 文件路径或 -（仅 --auth-mode=service_account_key 允许）")

	pos, err := a.parse(fs, args)
	if err != nil {
		return nil, err
	}
	if len(pos) > 0 {
		return nil, usageErrorf("多余的位置参数：严禁在命令行参数中传递凭据；用法：kiln cloud gcp import --from-gcloud [--dry-run] [--json]")
	}
	if !*fromGcloud {
		return nil, &cliError{
			Code:      "usage_error",
			Message:   "缺少 --from-gcloud 参数",
			NextSteps: []string{"预览导入：kiln cloud gcp import --from-gcloud --dry-run --json"},
			ExitCode:  exitUsage,
		}
	}
	set := visitedFlags(fs)
	mode := strings.TrimSpace(*authMode)
	if err := validateCLIAuthMode(mode); err != nil {
		return nil, err
	}
	if mode == "" {
		mode = gcp.AuthModeWIFOIDC
	}
	if mode == gcp.AuthModeWIFOIDC && set["credentials-file"] {
		return nil, usageErrorf("wif_oidc 无密钥模式不能同时传 --credentials-file")
	}
	if mode == gcp.AuthModeServiceAccountKey && (strings.TrimSpace(*wifPool) != "" ||
		strings.TrimSpace(*wifProvider) != "" ||
		strings.TrimSpace(*wifAudience) != "" ||
		strings.TrimSpace(*wifSubject) != "") {
		return nil, usageErrorf("service_account_key 模式不支持 --wif-* 参数")
	}
	if set["max-instances"] && *maxInstances < 0 {
		return nil, usageErrorf("--max-instances 必须是不少于 0 的整数")
	}
	return &gcpImportOptions{
		fromGcloud:         *fromGcloud,
		dryRun:             *dryRun,
		configuration:      strings.TrimSpace(*configuration),
		project:            strings.TrimSpace(*project),
		region:             strings.TrimSpace(*region),
		zone:               strings.TrimSpace(*zone),
		network:            strings.TrimSpace(*network),
		subnet:             strings.TrimSpace(*subnet),
		serviceAccount:     strings.TrimSpace(*serviceAccount),
		name:               strings.TrimSpace(*name),
		clusterTag:         strings.TrimSpace(*clusterTag),
		clusterTagSet:      set["cluster-tag"],
		maxInstances:       *maxInstances,
		maxInstancesSet:    set["max-instances"],
		wifPool:            strings.TrimSpace(*wifPool),
		wifProvider:        strings.TrimSpace(*wifProvider),
		wifAudience:        strings.TrimSpace(*wifAudience),
		wifSubject:         strings.TrimSpace(*wifSubject),
		authMode:           mode,
		authModeSet:        set["auth-mode"],
		credentialsFile:    strings.TrimSpace(*credsFile),
		credentialsFileSet: set["credentials-file"],
	}, nil
}

func (a *app) cloudGCPImport(ctx context.Context, args []string) error {
	opts, err := a.parseGCPImportOptions(args)
	if err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	res := &gcpImportResultJSON{
		Action:        "blocked",
		DryRun:        opts.dryRun,
		Server:        a.server,
		Prerequisites: []gcpImportPrereqCheck{},
		Verification: &gcpImportVerificationJSON{
			Verified:   []string{},
			Unverified: []string{},
			Checks:     []cloudConnectionCheckJSON{},
		},
	}

	var rawCreds []byte
	var credHint string
	var credEmail string
	if opts.authMode == gcp.AuthModeServiceAccountKey {
		var cerr error
		rawCreds, credHint, credEmail, cerr = a.loadAndValidateGCPServiceAccountKey(opts)
		if cerr != nil {
			return a.failGCPImport(res, cerr)
		}
	}

	discovered, existing, oidcInfo, blockErr := a.discoverAndCheckGCP(ctx, cl, opts, res, credHint, credEmail)
	res.Discovered = discovered
	if blockErr != nil {
		return a.failGCPImport(res, blockErr)
	}

	diff := buildGCPImportDiff(existing, discovered, opts, credHint)
	res.Diff = diff
	res.Action = diff.Action

	if opts.dryRun {
		res.OK = true
		res.Verification = &gcpImportVerificationJSON{
			OK:         true,
			AuthMode:   discovered.AuthMode.Value,
			Identity:   discovered.ServiceAccount.Value,
			Verified:   []string{},
			Unverified: []string{"remote_connection_probe", "compute.projects.get", "compute.instances.list", "compute.instances.live_create"},
			Checks: []cloudConnectionCheckJSON{{
				Name:    "dry_run",
				Status:  "unverified",
				Message: "dry-run 严格只读：已跳过远端写入、OIDC 密钥初始化与云端连通性探测",
			}},
		}
		if diff.Action != "unchanged" {
			res.NextSteps = []string{buildExecuteCommandHint(opts, discovered)}
		}
		return a.emitGCPImportResult(res)
	}

	if err := a.applyGCPImport(ctx, cl, opts, res, existing, oidcInfo, rawCreds); err != nil {
		return a.failGCPImport(res, err)
	}
	return a.emitGCPImportResult(res)
}

func (a *app) loadAndValidateGCPServiceAccountKey(opts *gcpImportOptions) (creds []byte, hint, clientEmail string, err error) {
	path := opts.credentialsFile
	if !opts.credentialsFileSet {
		path = "-"
	}
	raw, rerr := a.readCredentialsInput(path)
	if rerr != nil {
		return nil, "", "", rerr
	}
	var peek struct {
		Type        string `json:"type"`
		ClientEmail string `json:"client_email"`
	}
	if jerr := json.Unmarshal(raw, &peek); jerr != nil {
		return nil, "", "", &gcpBlockError{
			Code:      "invalid_credentials_json",
			Message:   "服务账号凭据不是合法 JSON",
			NextSteps: []string{"请传入有效的 GCP service_account JSON 文件或通过标准输入提供"},
		}
	}
	if peek.Type != "" && peek.Type != "service_account" {
		return nil, "", "", &gcpBlockError{
			Code:      "unsupported_credentials_type",
			Message:   fmt.Sprintf("禁止导入类型 %q 的本机用户/ADC 凭据或刷新令牌作为 Server 持久凭据，请改用默认 WIF 无密钥模式或专用 service_account JSON", peek.Type),
			NextSteps: []string{"推荐使用无密钥 WIF 导入：kiln cloud gcp import --from-gcloud --dry-run --json"},
		}
	}
	hint, herr := gcp.CredentialsHint(raw)
	if herr != nil {
		return nil, "", "", &gcpBlockError{
			Code:      "invalid_credentials_json",
			Message:   redactGcloudText(herr.Error(), string(raw)),
			NextSteps: []string{"请确认凭据包含有效的 service_account client_email 与 RSA private_key"},
		}
	}
	email := strings.TrimSpace(peek.ClientEmail)
	if opts.serviceAccount != "" && !strings.EqualFold(opts.serviceAccount, email) {
		return nil, "", "", &gcpBlockError{
			Code:       "service_account_mismatch",
			Message:    fmt.Sprintf("--service-account %s 与密钥 JSON 中的 client_email %s 不一致", opts.serviceAccount, email),
			Candidates: []string{"--service-account " + email},
			NextSteps:  []string{"修正 --service-account 或更换对应的服务账号密钥文件"},
		}
	}
	return raw, hint, email, nil
}

func (a *app) discoverAndCheckGCP(
	ctx context.Context,
	cl apiv1connect.AdminServiceClient,
	opts *gcpImportOptions,
	res *gcpImportResultJSON,
	credHint, credEmail string,
) (*gcpDiscoveredJSON, *apiv1.CloudProvider, *apiv1.CloudOIDCInfo, *gcpBlockError) {
	runner := a.gcloudExec()
	disc := &gcpDiscoveredJSON{
		Configuration:         gcpFieldValue{Value: cmp.Or(opts.configuration, "active"), Source: sourceDefault},
		VMServiceAccountEmail: gcpFieldValue{Value: "", Source: sourceDefault},
		AuthMode:              gcpFieldValue{Value: opts.authMode, Source: sourceDefault},
		CredentialsHint:       credHint,
	}
	if opts.configuration != "" {
		disc.Configuration = gcpFieldValue{Value: opts.configuration, Source: sourceFlag}
	}
	if opts.authModeSet {
		disc.AuthMode.Source = sourceFlag
	}

	gcfg, err := runGcloudJSON[gcloudConfigOutput](ctx, runner, opts.configuration, "config", "list")
	if err != nil {
		if be, ok := errors.AsType[*gcpBlockError](err); ok {
			return disc, nil, nil, be
		}
		return disc, nil, nil, &gcpBlockError{
			Code:      "gcloud_config_error",
			Message:   redactGcloudText(err.Error()),
			NextSteps: []string{"检查本机 gcloud 配置：gcloud config configurations list"},
		}
	}
	disc.GcloudAccountHint = maskEmail(gcfg.Core.Account)

	projectID, projSource, pblock := resolveGCPProject(ctx, runner, opts, gcfg.Core.Project)
	if pblock != nil {
		return disc, nil, nil, pblock
	}
	disc.ProjectID = gcpFieldValue{Value: projectID, Source: projSource}

	projMeta, err := runGcloudJSON[gcloudProject](ctx, runner, opts.configuration, "projects", "describe", projectID)
	if err != nil {
		if be, ok := errors.AsType[*gcpBlockError](err); ok {
			return disc, nil, nil, be
		}
		return disc, nil, nil, &gcpBlockError{
			Code:      "project_describe_failed",
			Message:   fmt.Sprintf("无法查询 GCP 项目 %s 元信息：%s", projectID, redactGcloudText(err.Error())),
			NextSteps: []string{fmt.Sprintf("确认本机账号有权限访问项目 %s，或用 --project 指定正确项目", projectID)},
			Retryable: true,
		}
	}
	disc.ProjectNumber = gcpFieldValue{Value: strings.TrimSpace(projMeta.ProjectNumber), Source: sourceGcloudDiscovery}

	provName := "gcp-" + projectID
	provNameSource := sourceDefault
	if opts.name != "" {
		provName = opts.name
		provNameSource = sourceFlag
	}
	disc.ProviderName = gcpFieldValue{Value: provName, Source: provNameSource}

	existing, err := findExistingProviderByName(ctx, cl, provName)
	if err != nil {
		return disc, nil, nil, &gcpBlockError{
			Code:      "server_query_failed",
			Message:   formatError(err),
			Retryable: true,
		}
	}
	if existing != nil {
		disc.ExistingProviderID = existing.Id
		disc.ExistingProviderName = existing.Name
		if existing.VmServiceAccountEmail != "" {
			disc.VMServiceAccountEmail = gcpFieldValue{Value: existing.VmServiceAccountEmail, Source: sourceDefault}
		}
	}
	applyProviderDefaults(disc, opts, existing)

	networks, subnets, listedSubnets, netBlock := discoverGCPNetworksAndSubnets(ctx, runner, opts, projectID, res)
	if netBlock != nil {
		return disc, existing, nil, netBlock
	}
	netRes, nblock := resolveNetworkAndSubnet(opts, projectID, gcfg.Compute.Region, gcfg.Compute.Zone, networks, subnets, listedSubnets)
	disc.Region = netRes.Region
	disc.Zone = netRes.Zone
	disc.Network = netRes.Network
	disc.Subnetwork = netRes.Subnetwork
	if nblock != nil {
		return disc, existing, nil, nblock
	}

	saField, sablock := resolveImportServiceAccount(ctx, runner, opts, projectID, credEmail)
	disc.ServiceAccount = saField
	if sablock != nil {
		return disc, existing, nil, sablock
	}

	var oidcInfo *apiv1.CloudOIDCInfo
	if opts.authMode == gcp.AuthModeWIFOIDC {
		oidcResp, oerr := cl.GetCloudOIDCInfo(ctx, req(&apiv1.GetCloudOIDCInfoRequest{EnsureKey: false}))
		if oerr != nil {
			return disc, existing, nil, &gcpBlockError{
				Code:      "server_oidc_unavailable",
				Message:   "无法读取 Kiln Server OIDC 元信息：" + formatError(oerr),
				NextSteps: []string{"确认 Server 已配置 KILN_PUBLIC_URL 与 KILN_MASTER_KEY，再运行 kiln cloud oidc info --json"},
				Retryable: true,
			}
		}
		oidcInfo = oidcResp.Msg.Info
		disc.OIDCIssuerURI = oidcInfo.IssuerUri
		disc.OIDCJWKSURI = oidcInfo.JwksUri
		disc.OIDCHTTPSReady = oidcInfo.HttpsReady
		disc.OIDCInitialized = oidcInfo.Initialized

		subVal := cmp.Or(oidcInfo.SubjectPrefix, "kiln:cloud:gcp:") + provName
		subSource := sourceDefault
		switch {
		case opts.wifSubject != "":
			subVal = opts.wifSubject
			subSource = sourceFlag
		case existing != nil && existing.AuthMode == gcp.AuthModeWIFOIDC && existing.WifSubject != "":
			subVal = existing.WifSubject
			subSource = sourceDefault
		}
		disc.WIFSubject = gcpFieldValue{Value: subVal, Source: subSource}
	}

	prereqBlock := runGCPPrerequisites(ctx, runner, opts, disc, oidcInfo, res)
	if prereqBlock != nil {
		return disc, existing, oidcInfo, prereqBlock
	}
	return disc, existing, oidcInfo, nil
}

func resolveGCPProject(ctx context.Context, runner gcloudRunner, opts *gcpImportOptions, cfgProject string) (string, string, *gcpBlockError) {
	if opts.project != "" {
		return opts.project, sourceFlag, nil
	}
	if strings.TrimSpace(cfgProject) != "" {
		return strings.TrimSpace(cfgProject), sourceGcloudConfig, nil
	}
	projects, err := runGcloudJSON[[]gcloudProject](ctx, runner, opts.configuration, "projects", "list")
	if err != nil {
		if be, ok := errors.AsType[*gcpBlockError](err); ok {
			return "", "", be
		}
		return "", "", &gcpBlockError{
			Code:      "project_not_found",
			Message:   "本机 gcloud 未设置默认项目且无法列举项目：" + redactGcloudText(err.Error()),
			NextSteps: []string{"使用 --project <PROJECT_ID> 显式指定目标 GCP 项目"},
		}
	}
	var active []string
	for _, p := range projects {
		if p.ProjectID != "" && (p.LifecycleState == "" || strings.EqualFold(p.LifecycleState, "ACTIVE")) {
			active = append(active, p.ProjectID)
		}
	}
	sort.Strings(active)
	switch len(active) {
	case 0:
		return "", "", &gcpBlockError{
			Code:      "project_not_found",
			Message:   "未发现活跃的 GCP 项目",
			NextSteps: []string{"使用 --project <PROJECT_ID> 指定项目，或检查 gcloud auth login 账号权限"},
		}
	case 1:
		return active[0], sourceGcloudDiscovery, nil
	default:
		cands := make([]string, 0, len(active))
		for _, id := range active {
			cands = append(cands, "--project "+id)
		}
		return "", "", &gcpBlockError{
			Code:       "ambiguous_project",
			Message:    fmt.Sprintf("本机 gcloud 未设置默认项目且发现 %d 个活跃项目，请显式指定", len(active)),
			Candidates: cands,
			NextSteps:  []string{"指定目标项目后重试：kiln cloud gcp import --from-gcloud --dry-run --json " + cands[0]},
		}
	}
}

func resolveImportServiceAccount(
	ctx context.Context,
	runner gcloudRunner,
	opts *gcpImportOptions,
	projectID, credEmail string,
) (gcpFieldValue, *gcpBlockError) {
	if opts.authMode == gcp.AuthModeServiceAccountKey {
		if isDefaultOrManagedSA(credEmail) {
			return gcpFieldValue{}, &gcpBlockError{
				Code:    "default_service_account_forbidden",
				Message: fmt.Sprintf("禁止使用默认或 Google 托管服务账号 %s 作为 Kiln 控制面身份，请改用专用最小权限服务账号", credEmail),
				NextSteps: []string{
					fmt.Sprintf("gcloud iam service-accounts create kiln-autoscale --project=%s --display-name=\"Kiln Autoscale\"", projectID),
				},
			}
		}
		src := sourceFlag
		if !opts.credentialsFileSet && opts.serviceAccount == "" {
			src = sourceDefault
		}
		return gcpFieldValue{Value: credEmail, Source: src}, nil
	}
	if opts.serviceAccount != "" {
		return resolveServiceAccount(opts.serviceAccount, projectID, nil)
	}
	sas, err := runGcloudJSON[[]gcloudServiceAccount](ctx, runner, opts.configuration,
		"iam", "service-accounts", "list", "--project", projectID)
	if err != nil {
		if be, ok := errors.AsType[*gcpBlockError](err); ok {
			return gcpFieldValue{}, be
		}
		return gcpFieldValue{}, &gcpBlockError{
			Code:      "service_account_list_failed",
			Message:   fmt.Sprintf("无法列举项目 %s 的服务账号：%s", projectID, redactGcloudText(err.Error())),
			NextSteps: []string{"请使用 --service-account <EMAIL> 显式指定专用最小权限服务账号"},
		}
	}
	return resolveServiceAccount("", projectID, sas)
}

func applyProviderDefaults(disc *gcpDiscoveredJSON, opts *gcpImportOptions, existing *apiv1.CloudProvider) {
	switch {
	case opts.clusterTagSet:
		disc.ClusterTag = gcpFieldValue{Value: cmp.Or(opts.clusterTag, defaultGCPClusterTag), Source: sourceFlag}
	case existing != nil && existing.ClusterTag != "":
		disc.ClusterTag = gcpFieldValue{Value: existing.ClusterTag, Source: sourceDefault}
	default:
		disc.ClusterTag = gcpFieldValue{Value: defaultGCPClusterTag, Source: sourceDefault}
	}
	switch {
	case opts.maxInstancesSet:
		disc.MaxInstances = opts.maxInstances
	case existing != nil:
		disc.MaxInstances = existing.MaxInstances
	default:
		disc.MaxInstances = defaultGCPMaxInst
	}
}

func runGCPPrerequisites(
	ctx context.Context,
	runner gcloudRunner,
	opts *gcpImportOptions,
	disc *gcpDiscoveredJSON,
	oidcInfo *apiv1.CloudOIDCInfo,
	res *gcpImportResultJSON,
) *gcpBlockError {
	var blocks []*gcpBlockError
	addBlock := func(b *gcpBlockError) {
		if b != nil {
			blocks = append(blocks, b)
		}
	}

	if opts.authMode == gcp.AuthModeWIFOIDC {
		if oidcInfo == nil || !oidcInfo.HttpsReady {
			msg := fmt.Sprintf("Kiln Server 公网 OIDC Issuer 未就绪（issuer_uri=%q, https_ready=false）：GCP WIF 要求 KILN_PUBLIC_URL 使用公网 https:// 地址",
				disc.OIDCIssuerURI)
			res.Prerequisites = append(res.Prerequisites, gcpImportPrereqCheck{
				Name:    "server.oidc.https_ready",
				Status:  prereqBlocked,
				Message: msg,
			})
			addBlock(&gcpBlockError{
				Code:    "oidc_not_https_ready",
				Message: msg,
				NextSteps: []string{
					"在 kiln-server 配置公网 https:// 的 KILN_PUBLIC_URL 并重启后重试",
					"执行 kiln cloud oidc info --json 确认 https_ready=true",
				},
			})
		} else {
			res.Prerequisites = append(res.Prerequisites, gcpImportPrereqCheck{
				Name:    "server.oidc.https_ready",
				Status:  prereqOK,
				Message: fmt.Sprintf("Server OIDC Issuer 就绪：%s（initialized=%t）", oidcInfo.IssuerUri, oidcInfo.Initialized),
			})
		}
	}

	apiCheck, apiBlock := checkEnabledAPIs(ctx, runner, opts.configuration, disc.ProjectID.Value, opts.authMode)
	res.Prerequisites = append(res.Prerequisites, apiCheck)
	addBlock(apiBlock)

	if opts.authMode == gcp.AuthModeWIFOIDC {
		audField, parsedWIF, wifCheck, wifBlock := checkWIFProviderAndResolveAudience(
			ctx, runner, opts, disc.ProjectID.Value, disc.ProjectNumber.Value,
			disc.OIDCIssuerURI, disc.ServiceAccount.Value, disc.WIFSubject.Value,
		)
		disc.WIFAudience = audField
		res.Prerequisites = append(res.Prerequisites, wifCheck)
		addBlock(wifBlock)

		if parsedWIF.Canonical != "" {
			if parsedWIF.ProjectNumber == "" {
				parsedWIF.ProjectNumber = disc.ProjectNumber.Value
			}
			bindCheck, bindBlock := checkWIFServiceAccountBinding(
				ctx, runner, opts.configuration, disc.ProjectID.Value, disc.ServiceAccount.Value,
				parsedWIF, disc.WIFSubject.Value,
			)
			res.Prerequisites = append(res.Prerequisites, bindCheck)
			addBlock(bindBlock)
		}
	}

	iamCheck, iamBlock := checkSAComputeIAM(ctx, runner, opts.configuration, disc.ProjectID.Value, disc.ServiceAccount.Value)
	res.Prerequisites = append(res.Prerequisites, iamCheck)
	addBlock(iamBlock)

	if len(blocks) == 0 {
		return nil
	}
	primary := blocks[0]
	var nextSteps []string
	var candidates []string
	for _, b := range blocks {
		for _, s := range b.NextSteps {
			if !slices.Contains(nextSteps, s) {
				nextSteps = append(nextSteps, s)
			}
		}
		for _, c := range b.Candidates {
			if !slices.Contains(candidates, c) {
				candidates = append(candidates, c)
			}
		}
	}
	return &gcpBlockError{
		Code:       primary.Code,
		Message:    primary.Message,
		Candidates: candidates,
		NextSteps:  nextSteps,
		Retryable:  primary.Retryable,
	}
}

func findExistingProviderByName(ctx context.Context, cl apiv1connect.AdminServiceClient, name string) (*apiv1.CloudProvider, error) {
	resp, err := cl.ListCloudProviders(ctx, req(&apiv1.ListCloudProvidersRequest{}))
	if err != nil {
		return nil, err
	}
	for _, p := range resp.Msg.Providers {
		if p.Name == name {
			return p, nil
		}
	}
	return nil, nil
}

func buildGCPImportDiff(
	existing *apiv1.CloudProvider,
	disc *gcpDiscoveredJSON,
	opts *gcpImportOptions,
	credHint string,
) *gcpImportDiffJSON {
	if existing == nil {
		changes := []gcpImportDiffChange{
			{Field: "name", Before: "", After: disc.ProviderName.Value},
			{Field: "kind", Before: "", After: "gcp"},
			{Field: "auth_mode", Before: "", After: disc.AuthMode.Value},
			{Field: "project_id", Before: "", After: disc.ProjectID.Value},
			{Field: "network", Before: "", After: disc.Network.Value},
		}
		if disc.Subnetwork.Value != "" {
			changes = append(changes, gcpImportDiffChange{Field: "subnetwork", Before: "", After: disc.Subnetwork.Value})
		}
		changes = append(changes,
			gcpImportDiffChange{Field: "cluster_tag", Before: "", After: disc.ClusterTag.Value},
			gcpImportDiffChange{Field: "max_instances", Before: 0, After: disc.MaxInstances},
		)
		if disc.AuthMode.Value == gcp.AuthModeWIFOIDC {
			changes = append(changes,
				gcpImportDiffChange{Field: "wif_audience", Before: "", After: disc.WIFAudience.Value},
				gcpImportDiffChange{Field: "impersonate_service_account", Before: "", After: disc.ServiceAccount.Value},
				gcpImportDiffChange{Field: "wif_subject", Before: "", After: disc.WIFSubject.Value},
			)
		} else {
			changes = append(changes, gcpImportDiffChange{Field: "credentials_hint", Before: "", After: credHint})
		}
		return &gcpImportDiffJSON{Action: "create", Changes: changes}
	}

	changes := []gcpImportDiffChange{}
	addStr := func(field, before, after string) {
		if before != after {
			changes = append(changes, gcpImportDiffChange{Field: field, Before: before, After: after})
		}
	}

	curAuth := cmp.Or(existing.AuthMode, gcp.AuthModeServiceAccountKey)
	curNet := cmp.Or(existing.Network, defaultGCPNetworkRef)
	curTag := cmp.Or(existing.ClusterTag, defaultGCPClusterTag)

	addStr("auth_mode", curAuth, disc.AuthMode.Value)
	addStr("project_id", existing.ProjectId, disc.ProjectID.Value)
	addStr("network", curNet, disc.Network.Value)
	addStr("subnetwork", existing.Subnetwork, disc.Subnetwork.Value)
	addStr("cluster_tag", curTag, disc.ClusterTag.Value)
	if existing.MaxInstances != disc.MaxInstances {
		changes = append(changes, gcpImportDiffChange{
			Field:  "max_instances",
			Before: existing.MaxInstances,
			After:  disc.MaxInstances,
		})
	}
	if disc.AuthMode.Value == gcp.AuthModeWIFOIDC {
		addStr("wif_audience", existing.WifAudience, disc.WIFAudience.Value)
		addStr("impersonate_service_account", existing.ImpersonateServiceAccount, disc.ServiceAccount.Value)
		addStr("wif_subject", existing.WifSubject, disc.WIFSubject.Value)
	} else if curAuth != gcp.AuthModeServiceAccountKey || (credHint != "" && existing.CredentialsHint != credHint) {
		addStr("credentials_hint", existing.CredentialsHint, credHint)
	}

	action := "unchanged"
	if len(changes) > 0 {
		action = "update"
	}
	return &gcpImportDiffJSON{Action: action, Changes: changes}
}

func (a *app) applyGCPImport(
	ctx context.Context,
	cl apiv1connect.AdminServiceClient,
	opts *gcpImportOptions,
	res *gcpImportResultJSON,
	existing *apiv1.CloudProvider,
	oidcInfo *apiv1.CloudOIDCInfo,
	rawCreds []byte,
) error {
	disc := res.Discovered
	if disc.AuthMode.Value == gcp.AuthModeWIFOIDC && oidcInfo != nil && !oidcInfo.Initialized {
		initResp, err := cl.GetCloudOIDCInfo(ctx, req(&apiv1.GetCloudOIDCInfoRequest{EnsureKey: true}))
		if err != nil {
			return &gcpBlockError{
				Code:      "oidc_init_failed",
				Message:   "初始化 Server OIDC 签名密钥失败：" + formatError(err),
				Retryable: true,
			}
		}
		disc.OIDCInitialized = initResp.Msg.Info.Initialized
	}

	switch res.Action {
	case "unchanged":
		testResp, err := cl.TestCloudProvider(ctx, req(&apiv1.TestCloudProviderRequest{Id: existing.Id}))
		if err != nil {
			return err
		}
		p := toProviderJSON(testResp.Msg.Provider)
		res.Provider = &p
		res.Verification = toImportVerification(testResp.Msg.Report)
		if testResp.Msg.Report == nil || !testResp.Msg.Report.Ok {
			return buildRemoteProbeError(disc, testResp.Msg.Report, false)
		}
		res.OK = true
		return nil

	case "create":
		msg := &apiv1.CreateCloudProviderRequest{
			Name:               disc.ProviderName.Value,
			Kind:               "gcp",
			Enabled:            new(true),
			MaxInstances:       new(disc.MaxInstances),
			ProjectId:          disc.ProjectID.Value,
			Network:            disc.Network.Value,
			Subnetwork:         disc.Subnetwork.Value,
			ClusterTag:         disc.ClusterTag.Value,
			AuthMode:           disc.AuthMode.Value,
			ValidateConnection: true,
		}
		if disc.AuthMode.Value == gcp.AuthModeWIFOIDC {
			msg.WifAudience = disc.WIFAudience.Value
			msg.ImpersonateServiceAccount = disc.ServiceAccount.Value
			msg.WifSubject = disc.WIFSubject.Value
		} else {
			msg.CredentialsJson = rawCreds
		}
		resp, err := cl.CreateCloudProvider(ctx, req(msg))
		if err != nil {
			if rep := extractConnectionReportDetail(err); rep != nil {
				res.Verification = toImportVerification(rep)
				return buildRemoteProbeError(disc, rep, false)
			}
			return err
		}
		p := toProviderJSON(resp.Msg.Provider)
		res.Provider = &p
		res.Verification = toImportVerification(resp.Msg.Report)
		res.OK = true
		return nil

	case "update":
		msg := &apiv1.UpdateCloudProviderRequest{
			Id:                 existing.Id,
			ProjectId:          new(disc.ProjectID.Value),
			Network:            new(disc.Network.Value),
			Subnetwork:         new(disc.Subnetwork.Value),
			ClusterTag:         new(disc.ClusterTag.Value),
			MaxInstances:       new(disc.MaxInstances),
			AuthMode:           new(disc.AuthMode.Value),
			ValidateConnection: true,
		}
		if disc.AuthMode.Value == gcp.AuthModeWIFOIDC {
			msg.WifAudience = new(disc.WIFAudience.Value)
			msg.ImpersonateServiceAccount = new(disc.ServiceAccount.Value)
			msg.WifSubject = new(disc.WIFSubject.Value)
		} else if existing.AuthMode != gcp.AuthModeServiceAccountKey || (disc.CredentialsHint != "" && disc.CredentialsHint != existing.CredentialsHint) {
			msg.CredentialsJson = rawCreds
		}
		resp, err := cl.UpdateCloudProvider(ctx, req(msg))
		if err != nil {
			if rep := extractConnectionReportDetail(err); rep != nil {
				res.Verification = toImportVerification(rep)
				return buildRemoteProbeError(disc, rep, true)
			}
			return err
		}
		p := toProviderJSON(resp.Msg.Provider)
		res.Provider = &p
		res.Verification = toImportVerification(resp.Msg.Report)
		res.OK = true
		return nil
	}
	return nil
}

func toImportVerification(rep *apiv1.CloudConnectionReport) *gcpImportVerificationJSON {
	r := toReportJSON(rep)
	return &gcpImportVerificationJSON{
		OK:         r.OK,
		AuthMode:   r.AuthMode,
		Identity:   r.Identity,
		Verified:   r.Verified,
		Unverified: r.Unverified,
		Checks:     r.Checks,
	}
}

func buildRemoteProbeError(disc *gcpDiscoveredJSON, rep *apiv1.CloudConnectionReport, preservedExisting bool) *gcpBlockError {
	msg := "远端 Server 连通性探测未通过"
	if rep != nil && rep.ErrorMessage != "" {
		msg = redactGcloudText(rep.ErrorMessage)
	}
	if preservedExisting {
		msg = "远端连通性探测未通过，已保留原有可用配置：" + msg
	}
	var steps []string
	if disc != nil && disc.AuthMode.Value == gcp.AuthModeWIFOIDC {
		steps = []string{
			"检查 Server OIDC 元信息与公钥：kiln cloud oidc info --json",
			"若公网 JWKS 被 WAF/防火墙拦截，请导出静态 JWKS 并为 WIF Provider 配置 --jwk-json-path：kiln cloud oidc jwks > kiln-jwks.json",
			"确认专用服务账号已绑定 roles/iam.workloadIdentityUser 及最小 Compute 权限后重试导入",
		}
	} else {
		steps = []string{"核对服务账号密钥有效性、项目/网络配置及 IAM 权限后重试"}
	}
	return &gcpBlockError{
		Code:      "connection_test_failed",
		Message:   msg,
		NextSteps: steps,
		Retryable: true,
	}
}

func discoverGCPNetworksAndSubnets(
	ctx context.Context,
	runner gcloudRunner,
	opts *gcpImportOptions,
	projectID string,
	res *gcpImportResultJSON,
) ([]gcloudNetwork, []gcloudSubnetwork, bool, *gcpBlockError) {
	networks, netErr := runGcloudJSON[[]gcloudNetwork](ctx, runner, opts.configuration,
		"compute", "networks", "list", "--project", projectID)
	if be, ok := errors.AsType[*gcpBlockError](netErr); ok {
		return nil, nil, false, be
	}
	subnets, subErr := runGcloudJSON[[]gcloudSubnetwork](ctx, runner, opts.configuration,
		"compute", "networks", "subnets", "list", "--project", projectID)
	if be, ok := errors.AsType[*gcpBlockError](subErr); ok {
		return nil, nil, false, be
	}
	if netErr != nil || subErr != nil {
		cause := cmp.Or(errMsgOrEmpty(netErr), errMsgOrEmpty(subErr))
		res.Prerequisites = append(res.Prerequisites, gcpImportPrereqCheck{
			Name:    "gcp.network_discovery",
			Status:  prereqUnverified,
			Message: fmt.Sprintf("本机无权列举项目 VPC/子网（%s），无法自动排查自定义网络与区域冲突", redactGcloudText(cause)),
		})
		if opts.network == "" && opts.subnet == "" {
			return nil, nil, false, &gcpBlockError{
				Code:    "network_discovery_failed",
				Message: fmt.Sprintf("无法自动发现项目 %s 的 VPC/子网（%s），已阻止在未知网络拓扑下默认回退至 global/networks/default", projectID, redactGcloudText(cause)),
				NextSteps: []string{
					"显式指定目标网络与子网后重试：kiln cloud gcp import --from-gcloud --dry-run --json --network global/networks/<VPC> --subnet regions/<REGION>/subnetworks/<SUBNET>",
					"若确认项目使用默认网络，请显式传入 --network default",
				},
			}
		}
	}
	return networks, subnets, subErr == nil, nil
}

func errMsgOrEmpty(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func buildExecuteCommandHint(opts *gcpImportOptions, disc *gcpDiscoveredJSON) string {
	parts := []string{"kiln", "cloud", "gcp", "import", "--from-gcloud", "--json"}
	if opts.configuration != "" {
		parts = append(parts, "--configuration", opts.configuration)
	}
	if opts.project != "" {
		parts = append(parts, "--project", opts.project)
	}
	if opts.region != "" {
		parts = append(parts, "--region", opts.region)
	}
	if opts.zone != "" {
		parts = append(parts, "--zone", opts.zone)
	}
	if opts.network != "" {
		parts = append(parts, "--network", opts.network)
	}
	if opts.subnet != "" {
		parts = append(parts, "--subnet", opts.subnet)
	}
	if opts.serviceAccount != "" {
		parts = append(parts, "--service-account", opts.serviceAccount)
	}
	if opts.name != "" {
		parts = append(parts, "--name", opts.name)
	}
	if opts.clusterTagSet {
		parts = append(parts, "--cluster-tag", opts.clusterTag)
	}
	if opts.maxInstancesSet {
		parts = append(parts, "--max-instances", strconv.FormatInt(int64(opts.maxInstances), 10))
	}
	if opts.wifPool != "" {
		parts = append(parts, "--wif-pool", opts.wifPool)
	}
	if opts.wifProvider != "" {
		parts = append(parts, "--wif-provider", opts.wifProvider)
	}
	if opts.wifAudience != "" {
		parts = append(parts, "--wif-audience", opts.wifAudience)
	}
	if opts.wifSubject != "" {
		parts = append(parts, "--wif-subject", opts.wifSubject)
	}
	if opts.authModeSet || disc.AuthMode.Value != gcp.AuthModeWIFOIDC {
		parts = append(parts, "--auth-mode", disc.AuthMode.Value)
		if opts.credentialsFile != "" {
			parts = append(parts, "--credentials-file", opts.credentialsFile)
		}
	}
	return strings.Join(parts, " ")
}

func (a *app) failGCPImport(res *gcpImportResultJSON, err error) error {
	res.OK = false
	exitCode := exitError
	if be, ok := errors.AsType[*gcpBlockError](err); ok {
		res.ErrorCode = be.Code
		res.Message = redactGcloudText(be.Message)
		res.Candidates = be.Candidates
		res.NextSteps = be.NextSteps
		res.Retryable = be.Retryable
	} else if ce, ok := errors.AsType[*cliError](err); ok {
		res.ErrorCode = ce.Code
		res.Message = redactGcloudText(ce.Message)
		res.Candidates = ce.Candidates
		res.NextSteps = ce.NextSteps
		res.Retryable = ce.Retryable
		if ce.ExitCode != 0 {
			exitCode = ce.ExitCode
		}
	} else {
		ce := toCLIError(context.Background(), err)
		res.ErrorCode = ce.Code
		res.Message = redactGcloudText(ce.Message)
		res.Candidates = ce.Candidates
		res.NextSteps = ce.NextSteps
		res.Retryable = ce.Retryable
		exitCode = ce.ExitCode
	}
	if a.jsonOutput {
		return &cliError{
			Code:        res.ErrorCode,
			Message:     res.Message,
			Candidates:  res.Candidates,
			NextSteps:   res.NextSteps,
			Retryable:   res.Retryable,
			ExitCode:    exitCode,
			JSONPayload: res,
		}
	}
	a.printGCPImportHuman(res)
	return &cliError{
		Code:       res.ErrorCode,
		Message:    res.Message,
		Candidates: res.Candidates,
		NextSteps:  res.NextSteps,
		Retryable:  res.Retryable,
		ExitCode:   exitCode,
	}
}

func (a *app) emitGCPImportResult(res *gcpImportResultJSON) error {
	if a.jsonOutput {
		return a.writeJSON(res)
	}
	a.printGCPImportHuman(res)
	return nil
}

func (a *app) printGCPImportHuman(res *gcpImportResultJSON) {
	mode := "执行"
	if res.DryRun {
		mode = "预览（dry-run）"
	}
	fmt.Fprintf(a.stdout, "目标 Server：%s\n模式：%s  动作：%s\n", res.Server, mode, res.Action)
	if d := res.Discovered; d != nil {
		fmt.Fprintf(a.stdout, "项目：%s（#%s，来源：%s）\n", d.ProjectID.Value, d.ProjectNumber.Value, d.ProjectID.Source)
		if d.GcloudAccountHint != "" {
			fmt.Fprintf(a.stdout, "本机 gcloud 账号（仅只读发现）：%s\n", d.GcloudAccountHint)
		}
		fmt.Fprintf(a.stdout, "区域 / 可用区：%s（%s） / %s（%s）\n", d.Region.Value, d.Region.Source, d.Zone.Value, d.Zone.Source)
		fmt.Fprintf(a.stdout, "网络 / 子网：%s（%s） / %s（%s）\n", d.Network.Value, d.Network.Source, d.Subnetwork.Value, d.Subnetwork.Source)
		fmt.Fprintf(a.stdout, "认证模式：%s（%s）  控制面 SA：%s（%s）\n", d.AuthMode.Value, d.AuthMode.Source, d.ServiceAccount.Value, d.ServiceAccount.Source)
		fmt.Fprintf(a.stdout, "目标云账号名称：%s（%s）  集群标签：%s  实例上限：%d\n", d.ProviderName.Value, d.ProviderName.Source, d.ClusterTag.Value, d.MaxInstances)
		if d.AuthMode.Value == gcp.AuthModeWIFOIDC {
			fmt.Fprintf(a.stdout, "WIF Audience：%s（%s）\nWIF Subject：%s（%s）\n", d.WIFAudience.Value, d.WIFAudience.Source, d.WIFSubject.Value, d.WIFSubject.Source)
		}
	}
	if len(res.Prerequisites) > 0 {
		rows := make([][]string, 0, len(res.Prerequisites))
		for _, p := range res.Prerequisites {
			rows = append(rows, []string{p.Name, p.Status, p.Message})
		}
		a.table("前置检查\t状态\t说明", rows)
	}
	if res.Verification != nil && len(res.Verification.Checks) > 0 {
		rows := make([][]string, 0, len(res.Verification.Checks))
		for _, c := range res.Verification.Checks {
			rows = append(rows, []string{c.Name, c.Status, c.Message})
		}
		a.table("远端验证\t状态\t说明", rows)
		if len(res.Verification.Verified) > 0 {
			fmt.Fprintf(a.stdout, "已验证能力：%s\n", strings.Join(res.Verification.Verified, ", "))
		}
		if len(res.Verification.Unverified) > 0 {
			fmt.Fprintf(a.stdout, "未验证能力：%s\n", strings.Join(res.Verification.Unverified, ", "))
		}
	}
	if len(res.Candidates) > 0 {
		fmt.Fprintln(a.stdout, "候选项：")
		for _, c := range res.Candidates {
			fmt.Fprintf(a.stdout, "  %s\n", c)
		}
	}
	if len(res.NextSteps) > 0 {
		fmt.Fprintln(a.stdout, "下一步：")
		for _, s := range res.NextSteps {
			fmt.Fprintf(a.stdout, "  %s\n", s)
		}
	}
}
