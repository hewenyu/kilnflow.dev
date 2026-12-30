package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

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

	diff := buildGCPImportDiff(existing, discovered, credHint)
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

	if err := a.applyGCPImport(ctx, cl, res, existing, oidcInfo, rawCreds); err != nil {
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
