package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
)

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
	return gcpImportPrereqCheck{
		Name:   "gcp.sa.compute_iam",
		Status: prereqUnverified,
		Message: fmt.Sprintf("项目 %s 的直接 IAM 绑定中未发现服务账号 %s 的 Compute 角色（当前项目级角色：%s），可能来自组织/文件夹继承或缺失，将由远端探测验证",
			projectID, saEmail, cmp.Or(strings.Join(roles, ", "), "无")),
	}, nil
}
