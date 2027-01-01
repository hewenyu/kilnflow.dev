package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/autoscale"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

// CloudProviderDetail 是云账号的脱敏管理视图（不含明文凭据）。
type CloudProviderDetail struct {
	ID                        int64
	Name                      string
	Kind                      string
	Enabled                   bool
	MaxInstances              int
	MaxIdleCacheDisks         *int
	IdleCacheDisks            int
	ProjectID                 string
	Network                   string
	Subnetwork                string
	ClusterTag                string
	VMServiceAccountEmail     string
	AuthMode                  string
	WIFAudience               string
	ImpersonateServiceAccount string
	WIFSubject                string
	HasCredentials            bool
	CredentialsHint           string
	LastError                 string
	LastCheckedAt             *time.Time
	CreatedAt                 time.Time
	UpdatedAt                 time.Time
}

// CreateCloudProviderParams 是创建云账号的输入参数。
type CreateCloudProviderParams struct {
	Name                      string
	Kind                      string
	Enabled                   *bool
	MaxInstances              *int
	MaxIdleCacheDisks         *int
	ProjectID                 string
	Network                   string
	Subnetwork                string
	ClusterTag                string
	VMServiceAccountEmail     string
	Credentials               []byte
	AuthMode                  string
	WIFAudience               string
	ImpersonateServiceAccount string
	WIFSubject                string
	ValidateConnection        bool
}

// UpdateCloudProviderParams 是更新云账号的输入参数（nil 字段保持原值，空 Credentials 保留原凭据）。
type UpdateCloudProviderParams struct {
	Name                      *string
	Kind                      *string
	Enabled                   *bool
	MaxInstances              *int
	MaxIdleCacheDisks         *int
	ClearMaxIdleCacheDisks    bool
	ProjectID                 *string
	Network                   *string
	Subnetwork                *string
	ClusterTag                *string
	VMServiceAccountEmail     *string
	Credentials               []byte
	AuthMode                  *string
	WIFAudience               *string
	ImpersonateServiceAccount *string
	WIFSubject                *string
	ValidateConnection        bool
}

// CloudProviderWriteResult 返回新建或更新后的云账号视图及可选先探后写诊断报告。
type CloudProviderWriteResult struct {
	Provider *CloudProviderDetail
	Report   *cloud.ConnectionReport
}

func toCloudProviderDetail(prov autoscale.CloudProvider) CloudProviderDetail {
	var cfg cloud.ProviderConfig
	if len(prov.Config) > 0 {
		_ = json.Unmarshal(prov.Config, &cfg)
	}
	return CloudProviderDetail{
		ID:                        prov.ID,
		Name:                      prov.Name,
		Kind:                      prov.Kind,
		Enabled:                   prov.Enabled,
		MaxInstances:              prov.MaxInstances,
		MaxIdleCacheDisks:         cloneIntPtr(prov.MaxIdleCacheDisks),
		ProjectID:                 cfg.ProjectID,
		Network:                   cfg.Network,
		Subnetwork:                cfg.Subnetwork,
		ClusterTag:                cfg.ClusterTag,
		VMServiceAccountEmail:     cfg.ServiceAccountEmail,
		AuthMode:                  cfg.EffectiveAuthMode(),
		WIFAudience:               cfg.WIFAudience,
		ImpersonateServiceAccount: cfg.ImpersonateServiceAccount,
		WIFSubject:                cfg.WIFSubject,
		HasCredentials:            prov.HasCredentials,
		CredentialsHint:           prov.CredentialsHint,
		LastError:                 prov.LastError,
		LastCheckedAt:             prov.LastCheckedAt,
		CreatedAt:                 prov.CreatedAt,
		UpdatedAt:                 prov.UpdatedAt,
	}
}

func (s *Service) resolveProvider(ctx context.Context, id int64, name string) (*autoscale.CloudProvider, error) {
	if err := s.requireAutoscale(); err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if id <= 0 && name == "" {
		return nil, invalid(errors.New("需要提供云账号 ID 或名称"))
	}
	var (
		prov *autoscale.CloudProvider
		err  error
	)
	if id > 0 {
		prov, err = s.autoscale.GetProvider(ctx, id)
	} else {
		prov, err = s.autoscale.GetProviderByName(ctx, name)
	}
	if errors.Is(err, autoscale.ErrNotFound) {
		if id > 0 {
			return nil, notFound("云账号 #%d 不存在", id)
		}
		return nil, notFound("云账号 %s 不存在", name)
	}
	return prov, err
}

// ListCloudProviders 列出全部云账号的脱敏视图。
func (s *Service) ListCloudProviders(ctx context.Context) ([]CloudProviderDetail, error) {
	if err := s.requireAutoscale(); err != nil {
		return nil, err
	}
	providers, err := s.autoscale.ListProviders(ctx)
	if err != nil {
		return nil, err
	}
	idleByProv, _, err := s.autoscale.CountIdleCacheDisksByProvider(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]CloudProviderDetail, 0, len(providers))
	for _, p := range providers {
		detail := toCloudProviderDetail(p)
		detail.IdleCacheDisks = idleByProv[p.ID]
		out = append(out, detail)
	}
	return out, nil
}

// GetCloudProvider 按 ID 或名称返回单个云账号的脱敏视图。
func (s *Service) GetCloudProvider(ctx context.Context, id int64, name string) (*CloudProviderDetail, error) {
	prov, err := s.resolveProvider(ctx, id, name)
	if err != nil {
		return nil, err
	}
	idleByProv, _, err := s.autoscale.CountIdleCacheDisksByProvider(ctx)
	if err != nil {
		return nil, err
	}
	detail := toCloudProviderDetail(*prov)
	detail.IdleCacheDisks = idleByProv[prov.ID]
	return &detail, nil
}

func (s *Service) buildCreateProviderConfig(name string, params CreateCloudProviderParams) (authMode string, cfg cloud.ProviderConfig, creds []byte, err error) {
	authMode = strings.TrimSpace(params.AuthMode)
	if authMode == "" {
		authMode = cloud.AuthModeServiceAccountKey
	}
	creds = []byte(strings.TrimSpace(string(params.Credentials)))
	cfg = cloud.ProviderConfig{
		ProjectID:           strings.TrimSpace(params.ProjectID),
		Network:             strings.TrimSpace(params.Network),
		Subnetwork:          strings.TrimSpace(params.Subnetwork),
		ClusterTag:          strings.TrimSpace(params.ClusterTag),
		ServiceAccountEmail: strings.TrimSpace(params.VMServiceAccountEmail),
		AuthMode:            authMode,
	}

	switch authMode {
	case cloud.AuthModeWIFOIDC:
		if len(creds) > 0 {
			return "", cfg, nil, invalid(errors.New("WIF 无密钥模式不接受服务账号私钥 JSON"))
		}
		if err := s.requireMasterKey(); err != nil {
			return "", cfg, nil, err
		}
		cfg.WIFAudience = strings.TrimSpace(params.WIFAudience)
		cfg.ImpersonateServiceAccount = strings.TrimSpace(params.ImpersonateServiceAccount)
		cfg.WIFSubject = strings.TrimSpace(params.WIFSubject)
		if cfg.WIFSubject == "" {
			cfg.WIFSubject = DefaultGCPOIDCSubjectPrefix + name
		}
	case cloud.AuthModeServiceAccountKey:
		if strings.TrimSpace(params.WIFAudience) != "" ||
			strings.TrimSpace(params.ImpersonateServiceAccount) != "" ||
			strings.TrimSpace(params.WIFSubject) != "" {
			return "", cfg, nil, invalid(errors.New("service_account_key 模式不支持 WIF 字段，如需使用无密钥认证请设置 auth_mode=wif_oidc"))
		}
		if len(creds) == 0 {
			return "", cfg, nil, invalid(errors.New("新建云账号时必须提供凭据 JSON"))
		}
		if err := s.requireMasterKey(); err != nil {
			return "", cfg, nil, err
		}
	default:
		return "", cfg, nil, invalid(fmt.Errorf("不支持的认证模式 %q，仅支持 %q 或 %q", authMode, cloud.AuthModeServiceAccountKey, cloud.AuthModeWIFOIDC))
	}
	return authMode, cfg, creds, nil
}

// CreateCloudProvider 校验配置与认证模式，可选先探后写，落库并唤醒控制器。
func (s *Service) CreateCloudProvider(ctx context.Context, params CreateCloudProviderParams, actor string) (*CloudProviderWriteResult, error) {
	if err := s.requireAutoscale(); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(params.Name)
	if name == "" {
		return nil, invalid(errors.New("请填写云账号名称"))
	}
	kind := strings.TrimSpace(params.Kind)
	if kind == "" {
		kind = string(cloud.KindGCP)
	}
	drv, err := s.cloudDriver(kind)
	if err != nil {
		return nil, err
	}
	enabled := true
	if params.Enabled != nil {
		enabled = *params.Enabled
	}
	maxInst := DefaultProviderMaxInstances
	if params.MaxInstances != nil {
		maxInst = *params.MaxInstances
	}
	if maxInst < 0 {
		return nil, invalid(errors.New("max_instances 必须是不少于 0 的整数"))
	}
	if params.MaxIdleCacheDisks != nil && *params.MaxIdleCacheDisks < 0 {
		return nil, invalid(errors.New("max_idle_cache_disks 必须是不少于 0 的整数"))
	}

	authMode, cfg, creds, err := s.buildCreateProviderConfig(name, params)
	if err != nil {
		return nil, err
	}

	cfgJSON, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	hint, err := drv.ValidateProviderConfig(cfgJSON, creds)
	if err != nil {
		return nil, invalid(err)
	}

	var report *cloud.ConnectionReport
	if params.ValidateConnection {
		if _, err := s.autoscale.GetProviderByName(ctx, name); err == nil {
			return nil, connect.NewError(connect.CodeAlreadyExists, &CloudDuplicateNameError{Resource: "云账号", Name: name})
		} else if !errors.Is(err, autoscale.ErrNotFound) {
			return nil, err
		}
		report, err = s.probeCandidateProvider(ctx, drv, cfgJSON, creds)
		if err != nil {
			return nil, err
		}
	}

	var prov *autoscale.CloudProvider
	err = s.db.Tx(ctx, func(tx pgx.Tx) error {
		as := s.autoscale.WithTx(tx)
		created, qerr := as.CreateProvider(ctx, autoscale.ProviderInput{
			Name:              name,
			Kind:              kind,
			Enabled:           enabled,
			MaxInstances:      maxInst,
			MaxIdleCacheDisks: cloneIntPtr(params.MaxIdleCacheDisks),
			Config:            cfgJSON,
			Credentials:       creds,
			CredentialsHint:   hint,
		})
		if qerr != nil {
			return qerr
		}
		if report != nil {
			if herr := as.UpdateProviderHealth(ctx, created.ID, time.Now().UTC(), ""); herr != nil {
				return herr
			}
			refreshed, gerr := as.GetProvider(ctx, created.ID)
			if gerr != nil {
				return gerr
			}
			created = refreshed
		}
		if aerr := store.Audit(ctx, tx, actor, "autoscaling.provider.create", map[string]any{
			"id": created.ID, "name": created.Name, "kind": created.Kind, "auth_mode": authMode,
			"enabled": created.Enabled, "max_instances": created.MaxInstances,
			"max_idle_cache_disks": created.MaxIdleCacheDisks,
			"validated":            params.ValidateConnection, "rotated_credentials": false,
		}); aerr != nil {
			return aerr
		}
		prov = created
		return nil
	})
	if err != nil {
		if isPGUniqueViolation(err) {
			return nil, connect.NewError(connect.CodeAlreadyExists, &CloudDuplicateNameError{Resource: "云账号", Name: name})
		}
		return nil, err
	}
	s.kickAll()
	detail := toCloudProviderDetail(*prov)
	return &CloudProviderWriteResult{Provider: &detail, Report: report}, nil
}

func applyProviderConfigPatch(cfg *cloud.ProviderConfig, params UpdateCloudProviderParams) string {
	targetAuthMode := cfg.EffectiveAuthMode()
	if params.AuthMode != nil {
		m := strings.TrimSpace(*params.AuthMode)
		if m == "" {
			m = cloud.AuthModeServiceAccountKey
		}
		targetAuthMode = m
	}
	if params.ProjectID != nil {
		cfg.ProjectID = strings.TrimSpace(*params.ProjectID)
	}
	if params.Network != nil {
		cfg.Network = strings.TrimSpace(*params.Network)
	}
	if params.Subnetwork != nil {
		cfg.Subnetwork = strings.TrimSpace(*params.Subnetwork)
	}
	if params.ClusterTag != nil {
		cfg.ClusterTag = strings.TrimSpace(*params.ClusterTag)
	}
	if params.VMServiceAccountEmail != nil {
		cfg.ServiceAccountEmail = strings.TrimSpace(*params.VMServiceAccountEmail)
	}
	if params.WIFAudience != nil {
		cfg.WIFAudience = strings.TrimSpace(*params.WIFAudience)
	}
	if params.ImpersonateServiceAccount != nil {
		cfg.ImpersonateServiceAccount = strings.TrimSpace(*params.ImpersonateServiceAccount)
	}
	if params.WIFSubject != nil {
		cfg.WIFSubject = strings.TrimSpace(*params.WIFSubject)
	}
	cfg.AuthMode = targetAuthMode
	return targetAuthMode
}

func hasNonEmptyWIFPatch(params UpdateCloudProviderParams) bool {
	return (params.WIFAudience != nil && strings.TrimSpace(*params.WIFAudience) != "") ||
		(params.ImpersonateServiceAccount != nil && strings.TrimSpace(*params.ImpersonateServiceAccount) != "") ||
		(params.WIFSubject != nil && strings.TrimSpace(*params.WIFSubject) != "")
}

func (s *Service) resolveProviderUpdateAuth(
	ctx context.Context,
	existing *autoscale.CloudProvider,
	name, prevAuthMode, targetAuthMode string,
	cfg *cloud.ProviderConfig,
	params UpdateCloudProviderParams,
	newCreds []byte,
) (credsForValidation []byte, clearCredentials bool, err error) {
	switch targetAuthMode {
	case cloud.AuthModeWIFOIDC:
		if len(newCreds) > 0 {
			return nil, false, invalid(errors.New("WIF 无密钥模式不接受服务账号私钥 JSON"))
		}
		if err := s.requireMasterKey(); err != nil {
			return nil, false, err
		}
		if cfg.WIFSubject == "" {
			cfg.WIFSubject = DefaultGCPOIDCSubjectPrefix + name
		}
		clearCredentials = prevAuthMode != cloud.AuthModeWIFOIDC || existing.HasCredentials
		return nil, clearCredentials, nil
	case cloud.AuthModeServiceAccountKey:
		if hasNonEmptyWIFPatch(params) {
			return nil, false, invalid(errors.New("service_account_key 模式不支持 WIF 字段，如需切换无密钥认证请同时设置 auth_mode=wif_oidc"))
		}
		cfg.WIFAudience = ""
		cfg.ImpersonateServiceAccount = ""
		cfg.WIFSubject = ""
		if len(newCreds) > 0 {
			if err := s.requireMasterKey(); err != nil {
				return nil, false, err
			}
			return newCreds, false, nil
		}
		if prevAuthMode == cloud.AuthModeWIFOIDC || !existing.HasCredentials {
			return nil, false, invalid(errors.New("切换到服务账号密钥模式时必须提供新的凭据 JSON"))
		}
		creds, err := s.autoscale.DecryptProviderCredentials(ctx, existing.ID)
		return creds, false, err
	default:
		return nil, false, invalid(fmt.Errorf("不支持的认证模式 %q，仅支持 %q 或 %q", targetAuthMode, cloud.AuthModeServiceAccountKey, cloud.AuthModeWIFOIDC))
	}
}

func providerIdentityChanged(drv cloud.Driver, prevKind, newKind string, prevCfg, newCfg cloud.ProviderConfig) bool {
	return prevKind != newKind ||
		prevCfg.ProjectID != newCfg.ProjectID ||
		cloud.NormalizeClusterTag(drv, prevCfg.ClusterTag) != cloud.NormalizeClusterTag(drv, newCfg.ClusterTag) ||
		prevCfg.EffectiveAuthMode() != newCfg.EffectiveAuthMode() ||
		prevCfg.WIFAudience != newCfg.WIFAudience ||
		prevCfg.ImpersonateServiceAccount != newCfg.ImpersonateServiceAccount ||
		prevCfg.WIFSubject != newCfg.WIFSubject
}

func providerActiveUpdateError(name string, count int) error {
	return connect.NewError(connect.CodeFailedPrecondition,
		fmt.Errorf("云账号 %s 仍有 %d 台活跃弹性实例，存在活跃实例时禁止修改项目、集群标签或认证模式，请先停用并等待或手动终止后再修改", name, count))
}

func providerActiveCacheDisksUpdateError(name string, count int) error {
	return connect.NewError(connect.CodeFailedPrecondition,
		fmt.Errorf("云账号 %s 仍有 %d 块未释放缓存数据盘，存在未释放缓存盘时禁止修改项目、集群标签或认证模式，请先执行 kiln cloud disk list 查看并通过 kiln cloud disk delete <盘名> 清理后再修改", name, count))
}

func providerActiveDeleteError(name string, count int) error {
	return connect.NewError(connect.CodeFailedPrecondition,
		fmt.Errorf("云账号 %s 仍有 %d 台活跃弹性实例，请先停用并等待或手动终止后再删除", name, count))
}

func providerActiveCacheDisksDeleteError(name string, count int) error {
	return connect.NewError(connect.CodeFailedPrecondition,
		fmt.Errorf("云账号 %s 仍有 %d 块未释放缓存数据盘，请先执行 kiln cloud disk list 查看并通过 kiln cloud disk delete <盘名>（挂载中的盘需先终止实例）清理后再删除", name, count))
}

func (s *Service) checkProviderUpdateGuardAndProbe(
	ctx context.Context,
	existing *autoscale.CloudProvider,
	drv cloud.Driver,
	newName string,
	cfgJSON, credsForValidation []byte,
	identityChanged, validateConn bool,
) (*cloud.ConnectionReport, error) {
	if !validateConn {
		return nil, nil
	}
	if identityChanged {
		if err := s.autoscale.CheckNoActiveProviderResources(ctx, existing.ID); err != nil {
			if aerr, ok := errors.AsType[*autoscale.ActiveInstancesError](err); ok {
				return nil, providerActiveUpdateError(existing.Name, aerr.Count)
			}
			if derr, ok := errors.AsType[*autoscale.ActiveCacheDisksError](err); ok {
				return nil, providerActiveCacheDisksUpdateError(existing.Name, derr.Count)
			}
			return nil, err
		}
	}
	if newName != existing.Name {
		if dup, err := s.autoscale.GetProviderByName(ctx, newName); err == nil && dup.ID != existing.ID {
			return nil, connect.NewError(connect.CodeAlreadyExists, &CloudDuplicateNameError{Resource: "云账号", Name: newName})
		} else if err != nil && !errors.Is(err, autoscale.ErrNotFound) {
			return nil, err
		}
	}
	return s.probeCandidateProvider(ctx, drv, cfgJSON, credsForValidation)
}

func resolveProviderMaxIdleCacheDisks(existing *int, params UpdateCloudProviderParams) (*int, error) {
	if params.ClearMaxIdleCacheDisks && params.MaxIdleCacheDisks != nil {
		return nil, invalid(errors.New("不能同时设置和清除 max_idle_cache_disks"))
	}
	if params.ClearMaxIdleCacheDisks {
		return nil, nil
	}
	if params.MaxIdleCacheDisks != nil {
		if *params.MaxIdleCacheDisks < 0 {
			return nil, invalid(errors.New("max_idle_cache_disks 必须是不少于 0 的整数"))
		}
		return cloneIntPtr(params.MaxIdleCacheDisks), nil
	}
	return cloneIntPtr(existing), nil
}

// UpdateCloudProvider 更新云账号；未提供凭据时保留原有加密凭据或 WIF 字段，可选先探后写失败保旧。
func (s *Service) UpdateCloudProvider(ctx context.Context, id int64, targetName string, params UpdateCloudProviderParams, actor string) (*CloudProviderWriteResult, error) {
	existing, err := s.resolveProvider(ctx, id, targetName)
	if err != nil {
		return nil, err
	}

	name := existing.Name
	if params.Name != nil {
		name = strings.TrimSpace(*params.Name)
	}
	if name == "" {
		return nil, invalid(errors.New("请填写云账号名称"))
	}
	kind := existing.Kind
	if params.Kind != nil {
		kind = strings.TrimSpace(*params.Kind)
	}
	if kind == "" {
		kind = string(cloud.KindGCP)
	}
	drv, err := s.cloudDriver(kind)
	if err != nil {
		return nil, err
	}
	enabled := existing.Enabled
	if params.Enabled != nil {
		enabled = *params.Enabled
	}
	maxInst := existing.MaxInstances
	if params.MaxInstances != nil {
		maxInst = *params.MaxInstances
	}
	if maxInst < 0 {
		return nil, invalid(errors.New("max_instances 必须是不少于 0 的整数"))
	}
	maxIdle, err := resolveProviderMaxIdleCacheDisks(existing.MaxIdleCacheDisks, params)
	if err != nil {
		return nil, err
	}

	var prevCfg cloud.ProviderConfig
	if len(existing.Config) > 0 {
		_ = json.Unmarshal(existing.Config, &prevCfg)
	}
	cfg := prevCfg
	prevAuthMode := cfg.EffectiveAuthMode()
	targetAuthMode := applyProviderConfigPatch(&cfg, params)

	newCreds := []byte(strings.TrimSpace(string(params.Credentials)))
	credsForValidation, clearCredentials, err := s.resolveProviderUpdateAuth(ctx, existing, name, prevAuthMode, targetAuthMode, &cfg, params, newCreds)
	if err != nil {
		return nil, err
	}
	identityChanged := providerIdentityChanged(drv, existing.Kind, kind, prevCfg, cfg)

	cfgJSON, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	hint, err := drv.ValidateProviderConfig(cfgJSON, credsForValidation)
	if err != nil {
		return nil, invalid(err)
	}

	report, err := s.checkProviderUpdateGuardAndProbe(ctx, existing, drv, name, cfgJSON, credsForValidation, identityChanged, params.ValidateConnection)
	if err != nil {
		return nil, err
	}

	in := autoscale.ProviderInput{
		Name:              name,
		Kind:              kind,
		Enabled:           enabled,
		MaxInstances:      maxInst,
		MaxIdleCacheDisks: maxIdle,
		Config:            cfgJSON,
		ClearCredentials:  clearCredentials,
	}
	if len(newCreds) > 0 {
		in.Credentials = newCreds
		in.CredentialsHint = hint
	} else if targetAuthMode == cloud.AuthModeWIFOIDC {
		in.CredentialsHint = hint
	}

	var prov *autoscale.CloudProvider
	err = s.db.Tx(ctx, func(tx pgx.Tx) error {
		as := s.autoscale.WithTx(tx)
		updated, qerr := as.UpdateProviderGuarded(ctx, existing.ID, in, identityChanged)
		if qerr != nil {
			return qerr
		}
		if report != nil {
			if herr := as.UpdateProviderHealth(ctx, updated.ID, time.Now().UTC(), ""); herr != nil {
				return herr
			}
			refreshed, gerr := as.GetProvider(ctx, updated.ID)
			if gerr != nil {
				return gerr
			}
			updated = refreshed
		}
		if aerr := store.Audit(ctx, tx, actor, "autoscaling.provider.update", map[string]any{
			"id": updated.ID, "name": updated.Name, "kind": updated.Kind, "auth_mode": targetAuthMode,
			"enabled": updated.Enabled, "max_instances": updated.MaxInstances,
			"max_idle_cache_disks": updated.MaxIdleCacheDisks,
			"validated":            params.ValidateConnection, "rotated_credentials": len(newCreds) > 0,
		}); aerr != nil {
			return aerr
		}
		prov = updated
		return nil
	})
	if err != nil {
		if aerr, ok := errors.AsType[*autoscale.ActiveInstancesError](err); ok {
			return nil, providerActiveUpdateError(existing.Name, aerr.Count)
		}
		if derr, ok := errors.AsType[*autoscale.ActiveCacheDisksError](err); ok {
			return nil, providerActiveCacheDisksUpdateError(existing.Name, derr.Count)
		}
		if isPGUniqueViolation(err) {
			return nil, connect.NewError(connect.CodeAlreadyExists, &CloudDuplicateNameError{Resource: "云账号", Name: name})
		}
		return nil, err
	}
	s.kickAll()
	detail := toCloudProviderDetail(*prov)
	if idleByProv, _, ierr := s.autoscale.CountIdleCacheDisksByProvider(ctx); ierr == nil {
		detail.IdleCacheDisks = idleByProv[prov.ID]
	}
	return &CloudProviderWriteResult{Provider: &detail, Report: report}, nil
}

// RotateCloudProviderCredentials 单独轮换云账号凭据并更新脱敏提示。
func (s *Service) RotateCloudProviderCredentials(ctx context.Context, id int64, name string, creds []byte, actor string) (*CloudProviderDetail, error) {
	existing, err := s.resolveProvider(ctx, id, name)
	if err != nil {
		return nil, err
	}
	var existingCfg cloud.ProviderConfig
	if len(existing.Config) > 0 {
		_ = json.Unmarshal(existing.Config, &existingCfg)
	}
	if existingCfg.EffectiveAuthMode() == cloud.AuthModeWIFOIDC {
		return nil, connect.NewError(connect.CodeFailedPrecondition,
			errors.New("该云账号使用 WIF 无密钥认证，无需轮换私钥；如需轮换 OIDC 签名密钥请运行 kiln cloud oidc rotate"))
	}
	trimmed := []byte(strings.TrimSpace(string(creds)))
	if len(trimmed) == 0 {
		return nil, invalid(errors.New("轮换凭据时必须提供新的凭据 JSON"))
	}
	if err := s.requireMasterKey(); err != nil {
		return nil, err
	}
	drv, err := s.cloudDriver(existing.Kind)
	if err != nil {
		return nil, err
	}
	hint, err := drv.ValidateProviderConfig(existing.Config, trimmed)
	if err != nil {
		return nil, invalid(err)
	}
	var refreshed *autoscale.CloudProvider
	if err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		as := s.autoscale.WithTx(tx)
		if qerr := as.UpdateProviderCredentials(ctx, existing.ID, trimmed, hint); qerr != nil {
			return qerr
		}
		got, gerr := as.GetProvider(ctx, existing.ID)
		if gerr != nil {
			return gerr
		}
		if aerr := store.Audit(ctx, tx, actor, "autoscaling.provider.rotate_credentials", map[string]any{
			"id": got.ID, "name": got.Name, "credentials_hint": got.CredentialsHint,
		}); aerr != nil {
			return aerr
		}
		refreshed = got
		return nil
	}); err != nil {
		return nil, err
	}
	s.kickAll()
	detail := toCloudProviderDetail(*refreshed)
	return &detail, nil
}

// SetCloudProviderEnabled 启停单个云账号并唤醒控制器。
func (s *Service) SetCloudProviderEnabled(ctx context.Context, id int64, name string, enabled bool, actor string) (*CloudProviderDetail, error) {
	existing, err := s.resolveProvider(ctx, id, name)
	if err != nil {
		return nil, err
	}
	var refreshed *autoscale.CloudProvider
	if err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		as := s.autoscale.WithTx(tx)
		if qerr := as.SetProviderEnabled(ctx, existing.ID, enabled); qerr != nil {
			return qerr
		}
		got, gerr := as.GetProvider(ctx, existing.ID)
		if gerr != nil {
			return gerr
		}
		if aerr := store.Audit(ctx, tx, actor, "autoscaling.provider.toggle", map[string]any{
			"id": got.ID, "name": got.Name, "enabled": enabled,
		}); aerr != nil {
			return aerr
		}
		refreshed = got
		return nil
	}); err != nil {
		return nil, err
	}
	s.kickAll()
	detail := toCloudProviderDetail(*refreshed)
	return &detail, nil
}

// DeleteCloudProvider 在校验远端无本集群孤儿且事务内无活跃实例与未释放缓存盘（并先结算未入账终态记录）后删除云账号并唤醒控制器。
func (s *Service) DeleteCloudProvider(ctx context.Context, id int64, name string, actor string) (*CloudProviderDetail, error) {
	target, err := s.resolveProvider(ctx, id, name)
	if err != nil {
		return nil, err
	}
	skippedReason, err := s.checkNoRemoteProviderResources(ctx, target)
	if err != nil {
		return nil, err
	}
	if err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		if qerr := s.autoscale.WithTx(tx).DeleteProviderGuarded(ctx, target.ID); qerr != nil {
			return qerr
		}
		auditDetail := map[string]any{"id": target.ID, "name": target.Name}
		if skippedReason != "" {
			auditDetail["remote_check_skipped"] = skippedReason
		}
		return store.Audit(ctx, tx, actor, "autoscaling.provider.delete", auditDetail)
	}); err != nil {
		if aerr, ok := errors.AsType[*autoscale.ActiveInstancesError](err); ok {
			return nil, providerActiveDeleteError(target.Name, aerr.Count)
		}
		if derr, ok := errors.AsType[*autoscale.ActiveCacheDisksError](err); ok {
			return nil, providerActiveCacheDisksDeleteError(target.Name, derr.Count)
		}
		if errors.Is(err, autoscale.ErrNotFound) {
			return nil, notFound("云账号 #%d 不存在", target.ID)
		}
		return nil, err
	}
	s.kickAll()
	detail := toCloudProviderDetail(*target)
	return &detail, nil
}
