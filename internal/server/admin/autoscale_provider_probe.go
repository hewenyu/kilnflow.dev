package admin

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/cloud/gcp"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/autoscale"
)

// CloudProviderTestResult 返回刷新后的云账号视图与结构化连通性诊断报告。
type CloudProviderTestResult struct {
	Provider *CloudProviderDetail
	Report   *cloud.ConnectionReport
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func connectionValidationError(report *cloud.ConnectionReport, msg string) error {
	cerr := connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("连通性探测未通过，已拒绝写入：%s", msg))
	if report != nil {
		if detail, err := connect.NewErrorDetail(protoConnectionReport(report)); err == nil {
			cerr.AddDetail(detail)
		}
	}
	return cerr
}

func (s *Service) probeCandidateProvider(ctx context.Context, drv cloud.Driver, cfgJSON, creds []byte) (*cloud.ConnectionReport, error) {
	client, openErr := drv.Open(cfgJSON, creds)
	if openErr != nil {
		report := &cloud.ConnectionReport{
			OK: false,
			Checks: []cloud.ConnectionCheck{{
				Name:    "open",
				Status:  cloud.CheckStatusFailed,
				Message: openErr.Error(),
			}},
			ErrorMessage: openErr.Error(),
		}
		return report, connectionValidationError(report, openErr.Error())
	}
	testCtx, cancel := context.WithTimeout(ctx, ProviderTestTimeout)
	defer cancel()
	report, diagErr := cloud.DiagnoseConnection(testCtx, client)
	if report == nil {
		msg := cmp.Or(errString(diagErr), "连通性检查失败")
		report = &cloud.ConnectionReport{
			OK:           false,
			ErrorMessage: msg,
			Checks: []cloud.ConnectionCheck{{
				Name:    "connection",
				Status:  cloud.CheckStatusFailed,
				Message: msg,
			}},
		}
	}
	if !report.OK {
		msg := cmp.Or(report.ErrorMessage, errString(diagErr), "连通性检查失败")
		report.ErrorMessage = msg
		return report, connectionValidationError(report, msg)
	}
	return report, nil
}

// TestCloudProvider 执行只读分项连通性诊断，记录健康状态并返回结构化报告。
func (s *Service) TestCloudProvider(ctx context.Context, id int64, name string, actor string) (*CloudProviderTestResult, error) {
	prov, err := s.resolveProvider(ctx, id, name)
	if err != nil {
		return nil, err
	}
	drv, err := s.cloudDriver(prov.Kind)
	if err != nil {
		return nil, err
	}
	creds, err := s.autoscale.DecryptProviderCredentials(ctx, prov.ID)
	if err != nil {
		return nil, err
	}

	client, openErr := drv.Open(prov.Config, creds)
	if openErr != nil {
		now := time.Now().UTC()
		_ = s.autoscale.UpdateProviderHealth(ctx, prov.ID, now, openErr.Error())
		s.auditBestEffort(ctx, actor, "autoscaling.provider.test", map[string]any{
			"id": prov.ID, "name": prov.Name, "ok": false,
		})
		detail := s.providerDetailOrFallback(ctx, prov)
		return &CloudProviderTestResult{
			Provider: &detail,
			Report: &cloud.ConnectionReport{
				OK: false,
				Checks: []cloud.ConnectionCheck{{
					Name:    "open",
					Status:  cloud.CheckStatusFailed,
					Message: openErr.Error(),
				}},
				ErrorMessage: openErr.Error(),
			},
		}, nil
	}

	testCtx, cancel := context.WithTimeout(ctx, ProviderTestTimeout)
	defer cancel()
	report, diagErr := cloud.DiagnoseConnection(testCtx, client)
	if report == nil {
		msg := "连通性检查失败"
		if diagErr != nil {
			msg = diagErr.Error()
		}
		report = &cloud.ConnectionReport{
			OK:           false,
			ErrorMessage: msg,
			Checks: []cloud.ConnectionCheck{{
				Name:    "connection",
				Status:  cloud.CheckStatusFailed,
				Message: msg,
			}},
		}
	}
	if err := s.applyCacheDiskDiagnosticCheck(ctx, prov, report); err != nil {
		return nil, err
	}
	lastErr := ""
	if !report.OK {
		switch {
		case report.ErrorMessage != "":
			lastErr = report.ErrorMessage
		case diagErr != nil:
			lastErr = diagErr.Error()
		default:
			lastErr = "连通性检查失败"
		}
		report.ErrorMessage = lastErr
	}
	if err := s.autoscale.UpdateProviderHealth(ctx, prov.ID, time.Now().UTC(), lastErr); err != nil {
		s.log.Warn("记录云账号连通性检查结果失败", "provider_id", prov.ID, "err", err)
	}
	s.auditBestEffort(ctx, actor, "autoscaling.provider.test", map[string]any{
		"id": prov.ID, "name": prov.Name, "ok": report.OK,
		"auth_mode": report.AuthMode, "identity": report.Identity,
		"verified": report.Verified, "unverified": report.Unverified,
	})
	detail := s.providerDetailOrFallback(ctx, prov)
	return &CloudProviderTestResult{Provider: &detail, Report: report}, nil
}

func (s *Service) applyCacheDiskDiagnosticCheck(ctx context.Context, prov *autoscale.CloudProvider, report *cloud.ConnectionReport) error {
	templates, err := s.autoscale.ListTemplatesByProvider(ctx, prov.ID)
	if err != nil {
		return err
	}
	hasCacheDiskTemplate := false
	for _, tpl := range templates {
		if tpl.CacheDiskEnabled {
			hasCacheDiskTemplate = true
			break
		}
	}
	if !hasCacheDiskTemplate {
		return nil
	}
	var provCfg gcp.ProviderConfig
	if len(prov.Config) > 0 {
		_ = json.Unmarshal(prov.Config, &provCfg)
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
	return nil
}

func (s *Service) providerDetailOrFallback(ctx context.Context, fallback *autoscale.CloudProvider) CloudProviderDetail {
	if refreshed, err := s.autoscale.GetProvider(ctx, fallback.ID); err == nil {
		return toCloudProviderDetail(*refreshed)
	}
	return toCloudProviderDetail(*fallback)
}

func (s *Service) checkNoRemoteProviderResources(ctx context.Context, target *autoscale.CloudProvider) (skippedReason string, err error) {
	drv, err := s.cloudDriver(target.Kind)
	if err != nil {
		s.log.Warn("删除云账号前未找到云驱动，跳过远端孤儿检查", "provider", target.Name, "err", err)
		return "driver_unavailable", nil
	}
	creds, err := s.autoscale.DecryptProviderCredentials(ctx, target.ID)
	if err != nil {
		s.log.Warn("删除云账号前解密凭据失败，跳过远端孤儿检查", "provider", target.Name, "err", err)
		return "decrypt_credentials_failed", nil
	}
	client, err := drv.Open(target.Config, creds)
	if err != nil {
		s.log.Warn("删除云账号前打开云驱动失败，跳过远端孤儿检查", "provider", target.Name, "err", err)
		return "open_provider_failed", nil
	}
	clusterTag := "kiln"
	if len(target.Config) > 0 {
		var cfg struct {
			ClusterTag string `json:"cluster_tag"`
		}
		if json.Unmarshal(target.Config, &cfg) == nil && strings.TrimSpace(cfg.ClusterTag) != "" {
			clusterTag = strings.TrimSpace(cfg.ClusterTag)
		}
	}
	listCtx, cancel := context.WithTimeout(ctx, ProviderTestTimeout)
	defer cancel()
	remotes, err := client.ListInstances(listCtx, cloud.ListFilter{ClusterTag: clusterTag})
	if err != nil {
		if cloud.IsKind(err, cloud.ErrAuth) {
			s.log.Warn("删除云账号前查询远端实例鉴权失败，跳过远端孤儿检查并记录审计", "provider", target.Name, "err", err)
			return "list_instances_auth_error", nil
		}
		return "", connect.NewError(connect.CodeUnavailable,
			fmt.Errorf("删除云账号 %s 前查询远端实例失败，请稍后重试：%w", target.Name, err))
	}
	if len(remotes) > 0 {
		return "", connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("云账号 %s 在云端仍有 %d 台本集群托管实例（如 %s），请先清理后再删除", target.Name, len(remotes), remotes[0].Name))
	}
	if diskProv, ok := client.(cloud.CacheDiskProvider); ok {
		remoteDisks, err := diskProv.ListDisks(listCtx, cloud.ListFilter{ClusterTag: clusterTag})
		if err != nil {
			if cloud.IsKind(err, cloud.ErrAuth) {
				s.log.Warn("删除云账号前查询远端缓存数据盘鉴权失败，跳过远端盘检查并记录审计", "provider", target.Name, "err", err)
				return "list_disks_auth_error", nil
			}
			return "", connect.NewError(connect.CodeUnavailable,
				fmt.Errorf("删除云账号 %s 前查询远端缓存数据盘失败，请稍后重试：%w", target.Name, err))
		}
		if len(remoteDisks) > 0 {
			return "", connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("云账号 %s 在云端仍有 %d 块本集群缓存数据盘（如 %s），请先清理后再删除", target.Name, len(remoteDisks), remoteDisks[0].Name))
		}
	}
	return "", nil
}
