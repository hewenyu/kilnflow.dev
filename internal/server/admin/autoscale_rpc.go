package admin

import (
	"context"
	"time"

	"connectrpc.com/connect"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/autoscale"
)

func unixOrZero(t *time.Time) int64 {
	if t == nil || t.IsZero() {
		return 0
	}
	return t.Unix()
}

func protoMonthSummary(s CloudMonthSummary) *apiv1.CloudMonthSummary {
	return &apiv1.CloudMonthSummary{
		Month:            s.Month,
		ActiveInstances:  clampInt32(s.ActiveInstances),
		BootingInstances: clampInt32(s.BootingInstances),
		Launches:         clampInt32(s.Launches),
		Preemptions:      clampInt32(s.Preemptions),
		RuntimeSeconds:   s.RuntimeSeconds,
		ExecSeconds:      s.ExecSeconds,
		ComputeCostUsd:   s.ComputeCostUSD,
		LicenseCostUsd:   s.LicenseCostUSD,
		DiskCostUsd:      s.DiskCostUSD,
		IpCostUsd:        s.IPCostUSD,
		EstimatedCostUsd: s.EstimatedCostUSD,
	}
}

func protoCloudProvider(p CloudProviderDetail) *apiv1.CloudProvider {
	return &apiv1.CloudProvider{
		Id:                        p.ID,
		Name:                      p.Name,
		Kind:                      p.Kind,
		Enabled:                   p.Enabled,
		MaxInstances:              clampInt32(p.MaxInstances),
		ProjectId:                 p.ProjectID,
		Network:                   p.Network,
		Subnetwork:                p.Subnetwork,
		ClusterTag:                p.ClusterTag,
		VmServiceAccountEmail:     p.VMServiceAccountEmail,
		AuthMode:                  p.AuthMode,
		WifAudience:               p.WIFAudience,
		ImpersonateServiceAccount: p.ImpersonateServiceAccount,
		WifSubject:                p.WIFSubject,
		HasCredentials:            p.HasCredentials,
		CredentialsHint:           p.CredentialsHint,
		LastError:                 p.LastError,
		LastCheckedAt:             unixOrZero(p.LastCheckedAt),
		CreatedAt:                 p.CreatedAt.Unix(),
		UpdatedAt:                 p.UpdatedAt.Unix(),
	}
}

func protoConnectionReport(r *cloud.ConnectionReport) *apiv1.CloudConnectionReport {
	if r == nil {
		return nil
	}
	checks := make([]*apiv1.CloudConnectionCheck, 0, len(r.Checks))
	for _, c := range r.Checks {
		checks = append(checks, &apiv1.CloudConnectionCheck{
			Name:    c.Name,
			Status:  string(c.Status),
			Message: c.Message,
		})
	}
	return &apiv1.CloudConnectionReport{
		Ok:           r.OK,
		AuthMode:     r.AuthMode,
		Identity:     r.Identity,
		Checks:       checks,
		Verified:     r.Verified,
		Unverified:   r.Unverified,
		ErrorMessage: r.ErrorMessage,
	}
}

func protoCloudTemplate(t CloudTemplateDetail) *apiv1.CloudTemplate {
	return &apiv1.CloudTemplate{
		Id:                        t.ID,
		ProviderId:                t.ProviderID,
		ProviderName:              t.ProviderName,
		ProviderKind:              t.ProviderKind,
		Name:                      t.Name,
		Pool:                      t.Pool,
		ScaleMode:                 string(t.ScaleMode),
		Platforms:                 t.Platforms,
		Executors:                 t.Executors,
		Cpu:                       t.CPU,
		MemoryBytes:               t.MemoryBytes,
		MaxJobs:                   clampInt32(t.MaxJobs),
		NominalCapacity:           t.NominalCapacity,
		Spot:                      t.Spot,
		HourlyCostUsd:             t.HourlyCostUSD,
		OsLicensePerVcpuHourlyUsd: t.OSLicensePerVCPUHourlyUSD,
		DiskGbMonthlyUsd:          t.DiskGBMonthlyUSD,
		EphemeralIpHourlyUsd:      t.EphemeralIPHourlyUSD,
		MinBillingSeconds:         clampInt32(t.MinBillingSeconds),
		Priority:                  clampInt32(t.Priority),
		MaxInstances:              clampInt32(t.MaxInstances),
		QueueGraceSeconds:         clampInt32(t.QueueGraceSeconds),
		IdleTimeoutSeconds:        clampInt32(t.IdleTimeoutSeconds),
		FirstIdleTimeoutSeconds:   clampInt32(t.FirstIdleTimeoutSeconds),
		FastIdleTimeoutSeconds:    clampInt32(t.FastIdleTimeoutSeconds),
		MaxLifetimeSeconds:        clampInt32(t.MaxLifetimeSeconds),
		MachineType:               t.MachineType,
		Image:                     t.Image,
		DiskSizeGb:                t.DiskSizeGB,
		DiskType:                  t.DiskType,
		CacheDiskEnabled:          t.CacheDiskEnabled,
		CacheDiskSizeGb:           clampInt32(t.CacheDiskSizeGB),
		CacheDiskType:             t.CacheDiskType,
		Zones:                     t.Zones,
		ExternalIp:                t.ExternalIP,
		NetworkTier:               t.NetworkTier,
		RunnerDownloadUrl:         t.RunnerDownloadURL,
		StartupExtra:              t.StartupExtra,
		NetworkTags:               t.NetworkTags,
		CooldownUntil:             unixOrZero(t.CooldownUntil),
		LastError:                 t.LastError,
		CreatedAt:                 t.CreatedAt.Unix(),
		UpdatedAt:                 t.UpdatedAt.Unix(),
	}
}

func protoCloudInstance(i CloudInstanceDetail) *apiv1.CloudInstance {
	var runnerID int64
	if i.RunnerID != nil {
		runnerID = *i.RunnerID
	}
	var cacheDiskID int64
	if i.CacheDiskID != nil {
		cacheDiskID = *i.CacheDiskID
	}
	return &apiv1.CloudInstance{
		Id:                i.ID,
		ProviderId:        i.ProviderID,
		ProviderName:      i.ProviderName,
		ProviderKind:      i.ProviderKind,
		TemplateId:        i.TemplateID,
		TemplateName:      i.TemplateName,
		Name:              i.Name,
		Zone:              i.Zone,
		ProviderRef:       i.ProviderRef,
		RunnerId:          runnerID,
		CacheDiskId:       cacheDiskID,
		CacheDiskName:     i.CacheDiskName,
		State:             string(i.State),
		Spot:              i.Spot,
		HourlyCostUsd:     i.HourlyCostUSD,
		TriggerReason:     i.TriggerReason,
		TerminationReason: i.TerminationReason,
		JobsExecuted:      clampInt32(i.JobsExecuted),
		CreatedAt:         i.CreatedAt.Unix(),
		BootedAt:          unixOrZero(i.BootedAt),
		TerminatedAt:      unixOrZero(i.TerminatedAt),
		LastError:         i.LastError,
	}
}

func protoCloudCacheDisk(d CloudCacheDiskDetail) *apiv1.CloudCacheDisk {
	var attachedID int64
	if d.AttachedInstanceID != nil {
		attachedID = *d.AttachedInstanceID
	}
	return &apiv1.CloudCacheDisk{
		Id:                   d.ID,
		ProviderId:           d.ProviderID,
		ProviderName:         d.ProviderName,
		ProviderKind:         d.ProviderKind,
		TemplateId:           d.TemplateID,
		TemplateName:         d.TemplateName,
		Name:                 d.Name,
		Zone:                 d.Zone,
		ProviderRef:          d.ProviderRef,
		SizeGb:               clampInt32(d.SizeGB),
		DiskType:             d.DiskType,
		State:                string(d.State),
		AttachedInstanceId:   attachedID,
		AttachedInstanceName: d.AttachedInstanceName,
		BootFailures:         clampInt32(d.BootFailures),
		CooldownUntil:        unixOrZero(d.CooldownUntil),
		LastUsedAt:           d.LastUsedAt.Unix(),
		CreatedAt:            d.CreatedAt.Unix(),
		DeletedAt:            unixOrZero(d.DeletedAt),
		LastError:            d.LastError,
	}
}

func protoIntPtr(p *int32) *int {
	if p == nil {
		return nil
	}
	v := int(*p)
	return &v
}

func protoAutoscaleStatus(st *AutoscaleStatus) *apiv1.AutoscaleStatus {
	if st == nil {
		return nil
	}
	return &apiv1.AutoscaleStatus{
		Configured:     st.Configured,
		GlobalEnabled:  st.GlobalEnabled,
		SupportedKinds: st.SupportedKinds,
		CurrentMonth:   protoMonthSummary(st.CurrentMonth),
		Policy:         st.Policy,
	}
}

func (a *rpcAPI) GetAutoscaleStatus(ctx context.Context, _ *connect.Request[apiv1.GetAutoscaleStatusRequest]) (*connect.Response[apiv1.GetAutoscaleStatusResponse], error) {
	st, err := a.s.AutoscaleStatus(ctx)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.GetAutoscaleStatusResponse{
		Configured:     st.Configured,
		GlobalEnabled:  st.GlobalEnabled,
		SupportedKinds: st.SupportedKinds,
		CurrentMonth:   protoMonthSummary(st.CurrentMonth),
		Policy:         st.Policy,
	}), nil
}

func (a *rpcAPI) SetAutoscaleGlobal(ctx context.Context, req *connect.Request[apiv1.SetAutoscaleGlobalRequest]) (*connect.Response[apiv1.SetAutoscaleGlobalResponse], error) {
	enabled, err := a.s.SetAutoscaleGlobalEnabled(ctx, req.Msg.Enabled, rpcActor(ctx))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.SetAutoscaleGlobalResponse{GlobalEnabled: enabled}), nil
}

func (a *rpcAPI) SetAutoscalePolicy(ctx context.Context, req *connect.Request[apiv1.SetAutoscalePolicyRequest]) (*connect.Response[apiv1.SetAutoscalePolicyResponse], error) {
	st, err := a.s.SetAutoscalePolicy(ctx, req.Msg.Policy, rpcActor(ctx))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.SetAutoscalePolicyResponse{
		Status: protoAutoscaleStatus(st),
	}), nil
}

func (a *rpcAPI) ReplayAutoscale(ctx context.Context, req *connect.Request[apiv1.ReplayAutoscaleRequest]) (*connect.Response[apiv1.ReplayAutoscaleResponse], error) {
	idles := make([]int, 0, len(req.Msg.FastIdleSeconds))
	for _, sec := range req.Msg.FastIdleSeconds {
		idles = append(idles, int(sec))
	}
	report, err := a.s.ReplayAutoscale(ctx, ReplayAutoscaleParams{
		Days:            int(req.Msg.Days),
		Policies:        req.Msg.Policies,
		FastIdleSeconds: idles,
	})
	if err != nil {
		return nil, err
	}
	results := make([]*apiv1.ReplayAutoscaleScenarioResult, 0, len(report.Results))
	for _, r := range report.Results {
		results = append(results, &apiv1.ReplayAutoscaleScenarioResult{
			Policy:                string(r.Policy),
			FastIdleSeconds:       clampInt32(r.FastIdleSeconds),
			JobsTotal:             clampInt32(r.JobsTotal),
			Launches:              clampInt32(r.Launches),
			TotalVmSeconds:        r.TotalVMSeconds,
			ExecSeconds:           r.ExecSeconds,
			UtilizationPct:        r.UtilizationPct,
			EstimatedCostUsd:      r.EstimatedCostUSD,
			QueueWaitP50Sec:       r.QueueWaitP50Sec,
			QueueWaitP95Sec:       r.QueueWaitP95Sec,
			CompletionP50Sec:      r.CompletionP50Sec,
			CompletionP95Sec:      r.CompletionP95Sec,
			UncoveredJobs:         clampInt32(r.UncoveredJobs),
			BatchCompletionP50Sec: r.BatchCompletionP50Sec,
			BatchCompletionP95Sec: r.BatchCompletionP95Sec,
			ParallelLaunches:      clampInt32(r.ParallelLaunches),
			SerialReuses:          clampInt32(r.SerialReuses),
			IncrementalCostUsd:    r.IncrementalCostUSD,
			EstimatedSavedSeconds: r.EstimatedSavedSeconds,
			DecisionSummary:       r.DecisionSummary,
		})
	}
	return connect.NewResponse(&apiv1.ReplayAutoscaleResponse{
		WindowStart: report.WindowStart.Unix(),
		WindowEnd:   report.WindowEnd.Unix(),
		JobsCount:   clampInt32(report.JobsCount),
		RunsCount:   clampInt32(report.RunsCount),
		Results:     results,
	}), nil
}

func (a *rpcAPI) ListCloudProviders(ctx context.Context, _ *connect.Request[apiv1.ListCloudProvidersRequest]) (*connect.Response[apiv1.ListCloudProvidersResponse], error) {
	list, err := a.s.ListCloudProviders(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*apiv1.CloudProvider, 0, len(list))
	for _, p := range list {
		out = append(out, protoCloudProvider(p))
	}
	return connect.NewResponse(&apiv1.ListCloudProvidersResponse{Providers: out}), nil
}

func (a *rpcAPI) GetCloudProvider(ctx context.Context, req *connect.Request[apiv1.GetCloudProviderRequest]) (*connect.Response[apiv1.GetCloudProviderResponse], error) {
	prov, err := a.s.GetCloudProvider(ctx, req.Msg.Id, req.Msg.Name)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.GetCloudProviderResponse{Provider: protoCloudProvider(*prov)}), nil
}

func (a *rpcAPI) CreateCloudProvider(ctx context.Context, req *connect.Request[apiv1.CreateCloudProviderRequest]) (*connect.Response[apiv1.CreateCloudProviderResponse], error) {
	m := req.Msg
	res, err := a.s.CreateCloudProvider(ctx, CreateCloudProviderParams{
		Name:                      m.Name,
		Kind:                      m.Kind,
		Enabled:                   m.Enabled,
		MaxInstances:              protoIntPtr(m.MaxInstances),
		ProjectID:                 m.ProjectId,
		Network:                   m.Network,
		Subnetwork:                m.Subnetwork,
		ClusterTag:                m.ClusterTag,
		VMServiceAccountEmail:     m.VmServiceAccountEmail,
		Credentials:               m.CredentialsJson,
		AuthMode:                  m.AuthMode,
		WIFAudience:               m.WifAudience,
		ImpersonateServiceAccount: m.ImpersonateServiceAccount,
		WIFSubject:                m.WifSubject,
		ValidateConnection:        m.ValidateConnection,
	}, rpcActor(ctx))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.CreateCloudProviderResponse{
		Provider: protoCloudProvider(*res.Provider),
		Report:   protoConnectionReport(res.Report),
	}), nil
}

func (a *rpcAPI) UpdateCloudProvider(ctx context.Context, req *connect.Request[apiv1.UpdateCloudProviderRequest]) (*connect.Response[apiv1.UpdateCloudProviderResponse], error) {
	m := req.Msg
	res, err := a.s.UpdateCloudProvider(ctx, m.Id, m.TargetName, UpdateCloudProviderParams{
		Name:                      m.Name,
		Kind:                      m.Kind,
		Enabled:                   m.Enabled,
		MaxInstances:              protoIntPtr(m.MaxInstances),
		ProjectID:                 m.ProjectId,
		Network:                   m.Network,
		Subnetwork:                m.Subnetwork,
		ClusterTag:                m.ClusterTag,
		VMServiceAccountEmail:     m.VmServiceAccountEmail,
		Credentials:               m.CredentialsJson,
		AuthMode:                  m.AuthMode,
		WIFAudience:               m.WifAudience,
		ImpersonateServiceAccount: m.ImpersonateServiceAccount,
		WIFSubject:                m.WifSubject,
		ValidateConnection:        m.ValidateConnection,
	}, rpcActor(ctx))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.UpdateCloudProviderResponse{
		Provider: protoCloudProvider(*res.Provider),
		Report:   protoConnectionReport(res.Report),
	}), nil
}

func (a *rpcAPI) RotateCloudProviderCredentials(ctx context.Context, req *connect.Request[apiv1.RotateCloudProviderCredentialsRequest]) (*connect.Response[apiv1.RotateCloudProviderCredentialsResponse], error) {
	m := req.Msg
	prov, err := a.s.RotateCloudProviderCredentials(ctx, m.Id, m.Name, m.CredentialsJson, rpcActor(ctx))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.RotateCloudProviderCredentialsResponse{Provider: protoCloudProvider(*prov)}), nil
}

func (a *rpcAPI) SetCloudProviderEnabled(ctx context.Context, req *connect.Request[apiv1.SetCloudProviderEnabledRequest]) (*connect.Response[apiv1.SetCloudProviderEnabledResponse], error) {
	m := req.Msg
	prov, err := a.s.SetCloudProviderEnabled(ctx, m.Id, m.Name, m.Enabled, rpcActor(ctx))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.SetCloudProviderEnabledResponse{Provider: protoCloudProvider(*prov)}), nil
}

func (a *rpcAPI) TestCloudProvider(ctx context.Context, req *connect.Request[apiv1.TestCloudProviderRequest]) (*connect.Response[apiv1.TestCloudProviderResponse], error) {
	res, err := a.s.TestCloudProvider(ctx, req.Msg.Id, req.Msg.Name, rpcActor(ctx))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.TestCloudProviderResponse{
		Provider: protoCloudProvider(*res.Provider),
		Report:   protoConnectionReport(res.Report),
	}), nil
}

func (a *rpcAPI) DeleteCloudProvider(ctx context.Context, req *connect.Request[apiv1.DeleteCloudProviderRequest]) (*connect.Response[apiv1.DeleteCloudProviderResponse], error) {
	deleted, err := a.s.DeleteCloudProvider(ctx, req.Msg.Id, req.Msg.Name, rpcActor(ctx))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.DeleteCloudProviderResponse{Id: deleted.ID, Name: deleted.Name}), nil
}

func (a *rpcAPI) ListCloudTemplates(ctx context.Context, req *connect.Request[apiv1.ListCloudTemplatesRequest]) (*connect.Response[apiv1.ListCloudTemplatesResponse], error) {
	list, err := a.s.ListCloudTemplates(ctx, req.Msg.ProviderId, req.Msg.ProviderName)
	if err != nil {
		return nil, err
	}
	out := make([]*apiv1.CloudTemplate, 0, len(list))
	for _, t := range list {
		out = append(out, protoCloudTemplate(t))
	}
	return connect.NewResponse(&apiv1.ListCloudTemplatesResponse{Templates: out}), nil
}

func (a *rpcAPI) GetCloudTemplate(ctx context.Context, req *connect.Request[apiv1.GetCloudTemplateRequest]) (*connect.Response[apiv1.GetCloudTemplateResponse], error) {
	tpl, err := a.s.GetCloudTemplate(ctx, req.Msg.Id, req.Msg.Name)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.GetCloudTemplateResponse{Template: protoCloudTemplate(*tpl)}), nil
}

func (a *rpcAPI) CreateCloudTemplate(ctx context.Context, req *connect.Request[apiv1.CreateCloudTemplateRequest]) (*connect.Response[apiv1.CreateCloudTemplateResponse], error) {
	m := req.Msg
	tpl, err := a.s.CreateCloudTemplate(ctx, CreateCloudTemplateParams{
		ProviderID:                m.ProviderId,
		ProviderName:              m.ProviderName,
		Name:                      m.Name,
		Pool:                      m.Pool,
		ScaleMode:                 autoscale.ScaleMode(m.ScaleMode),
		Platforms:                 m.Platforms,
		Executors:                 m.Executors,
		CPU:                       m.Cpu,
		MemoryBytes:               m.MemoryBytes,
		MaxJobs:                   protoIntPtr(m.MaxJobs),
		NominalCapacity:           m.NominalCapacity,
		Spot:                      m.Spot,
		HourlyCostUSD:             m.HourlyCostUsd,
		OSLicensePerVCPUHourlyUSD: m.OsLicensePerVcpuHourlyUsd,
		DiskGBMonthlyUSD:          m.DiskGbMonthlyUsd,
		EphemeralIPHourlyUSD:      m.EphemeralIpHourlyUsd,
		MinBillingSeconds:         protoIntPtr(m.MinBillingSeconds),
		Priority:                  protoIntPtr(m.Priority),
		MaxInstances:              protoIntPtr(m.MaxInstances),
		QueueGraceSeconds:         protoIntPtr(m.QueueGraceSeconds),
		IdleTimeoutSeconds:        protoIntPtr(m.IdleTimeoutSeconds),
		FirstIdleTimeoutSeconds:   protoIntPtr(m.FirstIdleTimeoutSeconds),
		FastIdleTimeoutSeconds:    protoIntPtr(m.FastIdleTimeoutSeconds),
		MaxLifetimeSeconds:        protoIntPtr(m.MaxLifetimeSeconds),
		MachineType:               m.MachineType,
		Image:                     m.Image,
		DiskSizeGB:                m.DiskSizeGb,
		DiskType:                  m.DiskType,
		CacheDiskEnabled:          m.CacheDiskEnabled,
		CacheDiskSizeGB:           protoIntPtr(m.CacheDiskSizeGb),
		CacheDiskType:             m.CacheDiskType,
		Zones:                     m.Zones,
		ExternalIP:                m.ExternalIp,
		NetworkTier:               m.NetworkTier,
		RunnerDownloadURL:         m.RunnerDownloadUrl,
		StartupExtra:              m.StartupExtra,
		NetworkTags:               m.NetworkTags,
	}, rpcActor(ctx))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.CreateCloudTemplateResponse{Template: protoCloudTemplate(*tpl)}), nil
}

func (a *rpcAPI) UpdateCloudTemplate(ctx context.Context, req *connect.Request[apiv1.UpdateCloudTemplateRequest]) (*connect.Response[apiv1.UpdateCloudTemplateResponse], error) {
	m := req.Msg
	var scaleMode *autoscale.ScaleMode
	if m.ScaleMode != nil {
		v := autoscale.ScaleMode(*m.ScaleMode)
		scaleMode = &v
	}
	tpl, err := a.s.UpdateCloudTemplate(ctx, m.Id, m.TargetName, UpdateCloudTemplateParams{
		ProviderID:                m.ProviderId,
		ProviderName:              m.ProviderName,
		Name:                      m.Name,
		Pool:                      m.Pool,
		ScaleMode:                 scaleMode,
		Platforms:                 m.Platforms,
		SetPlatforms:              m.SetPlatforms,
		Executors:                 m.Executors,
		SetExecutors:              m.SetExecutors,
		CPU:                       m.Cpu,
		MemoryBytes:               m.MemoryBytes,
		MaxJobs:                   protoIntPtr(m.MaxJobs),
		NominalCapacity:           m.NominalCapacity,
		Spot:                      m.Spot,
		HourlyCostUSD:             m.HourlyCostUsd,
		OSLicensePerVCPUHourlyUSD: m.OsLicensePerVcpuHourlyUsd,
		DiskGBMonthlyUSD:          m.DiskGbMonthlyUsd,
		EphemeralIPHourlyUSD:      m.EphemeralIpHourlyUsd,
		MinBillingSeconds:         protoIntPtr(m.MinBillingSeconds),
		Priority:                  protoIntPtr(m.Priority),
		MaxInstances:              protoIntPtr(m.MaxInstances),
		QueueGraceSeconds:         protoIntPtr(m.QueueGraceSeconds),
		IdleTimeoutSeconds:        protoIntPtr(m.IdleTimeoutSeconds),
		FirstIdleTimeoutSeconds:   protoIntPtr(m.FirstIdleTimeoutSeconds),
		FastIdleTimeoutSeconds:    protoIntPtr(m.FastIdleTimeoutSeconds),
		MaxLifetimeSeconds:        protoIntPtr(m.MaxLifetimeSeconds),
		MachineType:               m.MachineType,
		Image:                     m.Image,
		DiskSizeGB:                m.DiskSizeGb,
		DiskType:                  m.DiskType,
		CacheDiskEnabled:          m.CacheDiskEnabled,
		CacheDiskSizeGB:           protoIntPtr(m.CacheDiskSizeGb),
		CacheDiskType:             m.CacheDiskType,
		Zones:                     m.Zones,
		SetZones:                  m.SetZones,
		ExternalIP:                m.ExternalIp,
		NetworkTier:               m.NetworkTier,
		RunnerDownloadURL:         m.RunnerDownloadUrl,
		StartupExtra:              m.StartupExtra,
		NetworkTags:               m.NetworkTags,
		SetNetworkTags:            m.SetNetworkTags,
	}, rpcActor(ctx))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.UpdateCloudTemplateResponse{Template: protoCloudTemplate(*tpl)}), nil
}

func (a *rpcAPI) SetCloudTemplateScaleMode(ctx context.Context, req *connect.Request[apiv1.SetCloudTemplateScaleModeRequest]) (*connect.Response[apiv1.SetCloudTemplateScaleModeResponse], error) {
	m := req.Msg
	tpl, err := a.s.SetCloudTemplateScaleMode(ctx, m.Id, m.Name, autoscale.ScaleMode(m.ScaleMode), rpcActor(ctx))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.SetCloudTemplateScaleModeResponse{Template: protoCloudTemplate(*tpl)}), nil
}

func (a *rpcAPI) DeleteCloudTemplate(ctx context.Context, req *connect.Request[apiv1.DeleteCloudTemplateRequest]) (*connect.Response[apiv1.DeleteCloudTemplateResponse], error) {
	deleted, err := a.s.DeleteCloudTemplate(ctx, req.Msg.Id, req.Msg.Name, rpcActor(ctx))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.DeleteCloudTemplateResponse{Id: deleted.ID, Name: deleted.Name}), nil
}

func (a *rpcAPI) ListCloudInstances(ctx context.Context, req *connect.Request[apiv1.ListCloudInstancesRequest]) (*connect.Response[apiv1.ListCloudInstancesResponse], error) {
	list, err := a.s.ListCloudInstances(ctx, req.Msg.ActiveOnly, int(req.Msg.Limit))
	if err != nil {
		return nil, err
	}
	out := make([]*apiv1.CloudInstance, 0, len(list))
	for _, i := range list {
		out = append(out, protoCloudInstance(i))
	}
	return connect.NewResponse(&apiv1.ListCloudInstancesResponse{Instances: out}), nil
}

func (a *rpcAPI) TerminateCloudInstance(ctx context.Context, req *connect.Request[apiv1.TerminateCloudInstanceRequest]) (*connect.Response[apiv1.TerminateCloudInstanceResponse], error) {
	inst, err := a.s.TerminateCloudInstance(ctx, req.Msg.Id, req.Msg.Name, rpcActor(ctx))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.TerminateCloudInstanceResponse{Instance: protoCloudInstance(*inst)}), nil
}

func (a *rpcAPI) ListCloudCacheDisks(ctx context.Context, req *connect.Request[apiv1.ListCloudCacheDisksRequest]) (*connect.Response[apiv1.ListCloudCacheDisksResponse], error) {
	list, err := a.s.ListCloudCacheDisks(ctx, req.Msg.IncludeTerminal, req.Msg.Template, int(req.Msg.Limit))
	if err != nil {
		return nil, err
	}
	out := make([]*apiv1.CloudCacheDisk, 0, len(list))
	for _, d := range list {
		out = append(out, protoCloudCacheDisk(d))
	}
	return connect.NewResponse(&apiv1.ListCloudCacheDisksResponse{Disks: out}), nil
}

func (a *rpcAPI) DeleteCloudCacheDisk(ctx context.Context, req *connect.Request[apiv1.DeleteCloudCacheDiskRequest]) (*connect.Response[apiv1.DeleteCloudCacheDiskResponse], error) {
	disk, err := a.s.DeleteCloudCacheDisk(ctx, req.Msg.Name, rpcActor(ctx))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.DeleteCloudCacheDiskResponse{Disk: protoCloudCacheDisk(*disk)}), nil
}

func (a *rpcAPI) GetCloudUsage(ctx context.Context, req *connect.Request[apiv1.GetCloudUsageRequest]) (*connect.Response[apiv1.GetCloudUsageResponse], error) {
	summary, err := a.s.GetCloudUsage(ctx, req.Msg.Month)
	if err != nil {
		return nil, err
	}
	rows := make([]*apiv1.CloudMonthlyUsage, 0, len(summary.MonthlyUsage))
	for _, u := range summary.MonthlyUsage {
		rows = append(rows, &apiv1.CloudMonthlyUsage{
			Month:            u.Month,
			ProviderKind:     u.ProviderKind,
			ProviderName:     u.ProviderName,
			TemplateName:     u.TemplateName,
			Spot:             u.Spot,
			Launches:         clampInt32(u.Launches),
			Failures:         clampInt32(u.Failures),
			Preemptions:      clampInt32(u.Preemptions),
			JobsExecuted:     clampInt32(u.JobsExecuted),
			RuntimeSeconds:   u.RuntimeSeconds,
			ExecSeconds:      u.ExecSeconds,
			ComputeCostUsd:   u.ComputeCostUSD,
			LicenseCostUsd:   u.LicenseCostUSD,
			DiskCostUsd:      u.DiskCostUSD,
			IpCostUsd:        u.IPCostUSD,
			EstimatedCostUsd: u.EstimatedCostUSD,
			UpdatedAt:        u.UpdatedAt.Unix(),
		})
	}
	return connect.NewResponse(&apiv1.GetCloudUsageResponse{
		MonthlyUsage: rows,
		CurrentMonth: protoMonthSummary(summary.CurrentMonth),
	}), nil
}

func protoCloudOIDCInfo(info CloudOIDCInfo) *apiv1.CloudOIDCInfo {
	keys := make([]*apiv1.CloudOIDCKey, 0, len(info.Keys))
	for _, k := range info.Keys {
		keys = append(keys, &apiv1.CloudOIDCKey{
			Kid:       k.Kid,
			Alg:       k.Alg,
			State:     string(k.State),
			CreatedAt: k.CreatedAt.Unix(),
			RotatedAt: unixOrZero(k.RotatedAt),
			ExpiresAt: unixOrZero(k.ExpiresAt),
		})
	}
	return &apiv1.CloudOIDCInfo{
		IssuerUri:     info.IssuerURI,
		JwksUri:       info.JWKSURI,
		HttpsReady:    info.HTTPSReady,
		Initialized:   info.Initialized,
		ActiveKid:     info.ActiveKid,
		SubjectPrefix: info.SubjectPrefix,
		JwksJson:      info.JWKSJSON,
		Keys:          keys,
	}
}

func (a *rpcAPI) GetCloudOIDCInfo(ctx context.Context, req *connect.Request[apiv1.GetCloudOIDCInfoRequest]) (*connect.Response[apiv1.GetCloudOIDCInfoResponse], error) {
	info, err := a.s.GetCloudOIDCInfo(ctx, req.Msg.EnsureKey)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.GetCloudOIDCInfoResponse{Info: protoCloudOIDCInfo(*info)}), nil
}

func (a *rpcAPI) RotateCloudOIDCKey(ctx context.Context, _ *connect.Request[apiv1.RotateCloudOIDCKeyRequest]) (*connect.Response[apiv1.RotateCloudOIDCKeyResponse], error) {
	info, err := a.s.RotateCloudOIDCKey(ctx, rpcActor(ctx))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.RotateCloudOIDCKeyResponse{Info: protoCloudOIDCInfo(*info)}), nil
}
