package main

import (
	"cmp"
	"context"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
	"github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1/apiv1connect"
	"github.com/hewenyu/kilnflow.dev/internal/cloud/gcp"
)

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
		return applyGCPImportUnchanged(ctx, cl, res, existing)
	case "create":
		return applyGCPImportCreate(ctx, cl, res, rawCreds)
	case "update":
		return applyGCPImportUpdate(ctx, cl, res, existing, rawCreds)
	}
	return nil
}

func applyGCPImportUnchanged(
	ctx context.Context,
	cl apiv1connect.AdminServiceClient,
	res *gcpImportResultJSON,
	existing *apiv1.CloudProvider,
) error {
	testResp, err := cl.TestCloudProvider(ctx, req(&apiv1.TestCloudProviderRequest{Id: existing.Id}))
	if err != nil {
		return err
	}
	p := toProviderJSON(testResp.Msg.Provider)
	res.Provider = &p
	res.Verification = toImportVerification(testResp.Msg.Report)
	if testResp.Msg.Report == nil || !testResp.Msg.Report.Ok {
		return buildRemoteProbeError(res.Discovered, testResp.Msg.Report, false)
	}
	res.OK = true
	return nil
}

func applyGCPImportCreate(
	ctx context.Context,
	cl apiv1connect.AdminServiceClient,
	res *gcpImportResultJSON,
	rawCreds []byte,
) error {
	disc := res.Discovered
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
}

func applyGCPImportUpdate(
	ctx context.Context,
	cl apiv1connect.AdminServiceClient,
	res *gcpImportResultJSON,
	existing *apiv1.CloudProvider,
	rawCreds []byte,
) error {
	disc := res.Discovered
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
