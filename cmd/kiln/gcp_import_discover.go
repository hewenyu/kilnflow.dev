package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
	"github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1/apiv1connect"
	"github.com/hewenyu/kilnflow.dev/internal/cloud/gcp"
)

func (a *app) discoverAndCheckGCP(
	ctx context.Context,
	cl apiv1connect.AdminServiceClient,
	opts *gcpImportOptions,
	res *gcpImportResultJSON,
	credHint, credEmail string,
) (*gcpDiscoveredJSON, *apiv1.CloudProvider, *apiv1.CloudOIDCInfo, *gcpBlockError) {
	runner := a.gcloudExec()
	disc := newInitialGCPDiscovered(opts, credHint)

	gcfg, pblock := discoverGCPProjectMeta(ctx, runner, opts, disc)
	if pblock != nil {
		return disc, nil, nil, pblock
	}

	provName := "gcp-" + disc.ProjectID.Value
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

	networks, subnets, listedSubnets, netBlock := discoverGCPNetworksAndSubnets(ctx, runner, opts, disc.ProjectID.Value, res)
	if netBlock != nil {
		return disc, existing, nil, netBlock
	}
	netRes, nblock := resolveNetworkAndSubnet(opts, disc.ProjectID.Value, gcfg.Compute.Region, gcfg.Compute.Zone, networks, subnets, listedSubnets)
	disc.Region = netRes.Region
	disc.Zone = netRes.Zone
	disc.Network = netRes.Network
	disc.Subnetwork = netRes.Subnetwork
	if nblock != nil {
		return disc, existing, nil, nblock
	}

	saField, sablock := resolveImportServiceAccount(ctx, runner, opts, disc.ProjectID.Value, credEmail)
	disc.ServiceAccount = saField
	if sablock != nil {
		return disc, existing, nil, sablock
	}

	oidcInfo, oidcBlock := resolveGCPImportOIDC(ctx, cl, opts, disc, existing, provName)
	if oidcBlock != nil {
		return disc, existing, nil, oidcBlock
	}

	prereqBlock := runGCPPrerequisites(ctx, runner, opts, disc, oidcInfo, res)
	if prereqBlock != nil {
		return disc, existing, oidcInfo, prereqBlock
	}
	return disc, existing, oidcInfo, nil
}

func newInitialGCPDiscovered(opts *gcpImportOptions, credHint string) *gcpDiscoveredJSON {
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
	return disc
}

func discoverGCPProjectMeta(
	ctx context.Context,
	runner gcloudRunner,
	opts *gcpImportOptions,
	disc *gcpDiscoveredJSON,
) (gcloudConfigOutput, *gcpBlockError) {
	gcfg, err := runGcloudJSON[gcloudConfigOutput](ctx, runner, opts.configuration, "config", "list")
	if err != nil {
		if be, ok := errors.AsType[*gcpBlockError](err); ok {
			return gcloudConfigOutput{}, be
		}
		return gcloudConfigOutput{}, &gcpBlockError{
			Code:      "gcloud_config_error",
			Message:   redactGcloudText(err.Error()),
			NextSteps: []string{"检查本机 gcloud 配置：gcloud config configurations list"},
		}
	}
	disc.GcloudAccountHint = maskEmail(gcfg.Core.Account)

	projectID, projSource, pblock := resolveGCPProject(ctx, runner, opts, gcfg.Core.Project)
	if pblock != nil {
		return gcfg, pblock
	}
	disc.ProjectID = gcpFieldValue{Value: projectID, Source: projSource}

	projMeta, err := runGcloudJSON[gcloudProject](ctx, runner, opts.configuration, "projects", "describe", projectID)
	if err != nil {
		if be, ok := errors.AsType[*gcpBlockError](err); ok {
			return gcfg, be
		}
		return gcfg, &gcpBlockError{
			Code:      "project_describe_failed",
			Message:   fmt.Sprintf("无法查询 GCP 项目 %s 元信息：%s", projectID, redactGcloudText(err.Error())),
			NextSteps: []string{fmt.Sprintf("确认本机账号有权限访问项目 %s，或用 --project 指定正确项目", projectID)},
			Retryable: true,
		}
	}
	disc.ProjectNumber = gcpFieldValue{Value: strings.TrimSpace(projMeta.ProjectNumber), Source: sourceGcloudDiscovery}
	return gcfg, nil
}

func resolveGCPImportOIDC(
	ctx context.Context,
	cl apiv1connect.AdminServiceClient,
	opts *gcpImportOptions,
	disc *gcpDiscoveredJSON,
	existing *apiv1.CloudProvider,
	provName string,
) (*apiv1.CloudOIDCInfo, *gcpBlockError) {
	if opts.authMode != gcp.AuthModeWIFOIDC {
		return nil, nil
	}
	oidcResp, oerr := cl.GetCloudOIDCInfo(ctx, req(&apiv1.GetCloudOIDCInfoRequest{EnsureKey: false}))
	if oerr != nil {
		return nil, &gcpBlockError{
			Code:      "server_oidc_unavailable",
			Message:   "无法读取 Kiln Server OIDC 元信息：" + formatError(oerr),
			NextSteps: []string{"确认 Server 已配置 KILN_PUBLIC_URL 与 KILN_MASTER_KEY，再运行 kiln cloud oidc info --json"},
			Retryable: true,
		}
	}
	oidcInfo := oidcResp.Msg.Info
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
	return oidcInfo, nil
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
