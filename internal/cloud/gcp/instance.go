package gcp

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
)

type insertInstanceRequest struct {
	Name              string                    `json:"name"`
	MachineType       string                    `json:"machineType"`
	Labels            map[string]string         `json:"labels"`
	Disks             []attachedDisk            `json:"disks"`
	NetworkInterfaces []networkInterface        `json:"networkInterfaces"`
	Metadata          *instanceMetadata         `json:"metadata,omitempty"`
	Tags              *networkTagsPayload       `json:"tags,omitempty"`
	ServiceAccounts   []instanceServiceAccount  `json:"serviceAccounts,omitempty"`
	Scheduling        *instanceSchedulingConfig `json:"scheduling,omitempty"`
}

type attachedDisk struct {
	Type             string                `json:"type,omitempty"`
	Boot             bool                  `json:"boot"`
	AutoDelete       bool                  `json:"autoDelete"`
	DeviceName       string                `json:"deviceName,omitempty"`
	Mode             string                `json:"mode,omitempty"`
	Source           string                `json:"source,omitempty"`
	InitializeParams *diskInitializeParams `json:"initializeParams,omitempty"`
}

type diskInitializeParams struct {
	DiskName    string            `json:"diskName,omitempty"`
	SourceImage string            `json:"sourceImage,omitempty"`
	DiskSizeGB  int64             `json:"diskSizeGb,omitempty"`
	DiskType    string            `json:"diskType,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
}

type resolvedCacheDisk struct {
	reuse       bool
	name        string
	zone        string
	providerRef string
	deviceName  string
	sizeGB      int64
	diskType    string
}

type networkInterface struct {
	Network       string         `json:"network"`
	Subnetwork    string         `json:"subnetwork,omitempty"`
	AccessConfigs []accessConfig `json:"accessConfigs,omitempty"`
}

type accessConfig struct {
	Type        string `json:"type"`
	Name        string `json:"name"`
	NetworkTier string `json:"networkTier,omitempty"`
}

type instanceMetadata struct {
	Items []metadataItem `json:"items"`
}

type metadataItem struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type networkTagsPayload struct {
	Items []string `json:"items"`
}

type instanceServiceAccount struct {
	Email  string   `json:"email"`
	Scopes []string `json:"scopes"`
}

type instanceSchedulingConfig struct {
	ProvisioningModel         string `json:"provisioningModel"`
	InstanceTerminationAction string `json:"instanceTerminationAction"`
	OnHostMaintenance         string `json:"onHostMaintenance"`
	AutomaticRestart          bool   `json:"automaticRestart"`
}

type gcpInstanceResource struct {
	Name              string            `json:"name"`
	Zone              string            `json:"zone"`
	SelfLink          string            `json:"selfLink"`
	Status            string            `json:"status"`
	Labels            map[string]string `json:"labels"`
	CreationTimestamp string            `json:"creationTimestamp"`
}

type aggregatedInstancesResponse struct {
	Items map[string]struct {
		Instances []gcpInstanceResource `json:"instances"`
	} `json:"items"`
	NextPageToken string `json:"nextPageToken"`
}

func (p *provider) CreateInstance(ctx context.Context, spec cloud.CreateSpec) (cloud.CreateResult, error) {
	if strings.TrimSpace(spec.Name) == "" {
		return cloud.CreateResult{}, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "实例名称不能为空"}
	}
	tpl, err := ParseTemplateConfig(spec.TemplateConfig)
	if err != nil {
		return cloud.CreateResult{}, err
	}
	cacheDisk, err := resolveCacheDisk(spec.CacheDisk, tpl)
	if err != nil {
		return cloud.CreateResult{}, err
	}
	zones, err := resolveCreateZones(spec, tpl, cacheDisk)
	if err != nil {
		return cloud.CreateResult{}, err
	}
	clusterTag := SanitizeLabel(cmp.Or(spec.ClusterTag, p.cfg.ClusterTag, cloud.DefaultClusterTag))
	if clusterTag == "" {
		return cloud.CreateResult{}, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "cluster_tag 清理后为空"}
	}
	labels := map[string]string{
		labelManagedBy: labelManagedByValue,
		labelCluster:   clusterTag,
		labelProvider:  strconv.FormatInt(spec.ProviderID, 10),
		labelTemplate:  strconv.FormatInt(spec.TemplateID, 10),
	}
	metaKey, script := buildStartupScript(spec, tpl)

	var lastZoneErr error
	for i, zone := range zones {
		payload := p.buildInsertPayload(spec, tpl, zone, labels, metaKey, script, cacheDisk)
		endpoint := fmt.Sprintf("%s/compute/v1/projects/%s/zones/%s/instances",
			p.apiURL, url.PathEscape(p.cfg.ProjectID), url.PathEscape(zone))
		if reqID := zoneCreateRequestID(spec.RequestID, zone, i); reqID != "" {
			endpoint += "?requestId=" + url.QueryEscape(reqID)
		}

		status, body, err := p.doJSON(ctx, http.MethodPost, endpoint, payload)
		if err != nil {
			return cloud.CreateResult{}, err
		}
		if status < http.StatusOK || status >= http.StatusMultipleChoices {
			if shouldFallbackZone(status, body) {
				lastZoneErr = classifyComputeError(status, body, fmt.Sprintf("可用区 %s 创建实例失败", zone))
				continue
			}
			return cloud.CreateResult{}, classifyComputeError(status, body, fmt.Sprintf("可用区 %s 创建实例失败", zone))
		}
		op, err := parseZoneOperation(body, fmt.Sprintf("可用区 %s 创建实例", zone))
		if err != nil {
			return cloud.CreateResult{}, err
		}
		op, err = p.waitZoneOperation(ctx, zone, op, fmt.Sprintf("可用区 %s 创建实例", zone))
		if err != nil {
			return cloud.CreateResult{}, err
		}
		if fallback, opErr := classifyZoneOpError(zone, op, "创建实例"); opErr != nil {
			if fallback {
				lastZoneErr = opErr
				continue
			}
			return cloud.CreateResult{}, opErr
		}
		ref := cmp.Or(op.TargetLink, fmt.Sprintf("projects/%s/zones/%s/instances/%s", p.cfg.ProjectID, zone, spec.Name))
		return cloud.CreateResult{
			Zone:            zone,
			ProviderRef:     ref,
			DiskProviderRef: createdDiskProviderRef(p.cfg.ProjectID, zone, cacheDisk),
		}, nil
	}

	return cloud.CreateResult{}, &cloud.CloudError{
		Kind:    cloud.ErrStockout,
		Message: fmt.Sprintf("所有候选可用区（%s）均因容量或配额不足无法创建实例", strings.Join(zones, ",")),
		Err:     lastZoneErr,
	}
}

func zoneCreateRequestID(base, zone string, attempt int) string {
	if base == "" || attempt == 0 {
		return base
	}
	sum := sha256.Sum256([]byte(base + "\x00" + zone))
	sum[6] = (sum[6] & 0x0f) | 0x50
	sum[8] = (sum[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

func resolveCacheDisk(d *cloud.CacheDiskAttachment, tpl TemplateConfig) (*resolvedCacheDisk, error) {
	if d == nil {
		return nil, nil
	}
	deviceName := cmp.Or(strings.TrimSpace(d.DeviceName), cloud.DefaultCacheDiskDeviceName)
	if !isValidDeviceName(deviceName) {
		return nil, &cloud.CloudError{
			Kind:    cloud.ErrInvalidConfig,
			Message: fmt.Sprintf("缓存数据盘 device_name 无效：%q", deviceName),
		}
	}
	zone := strings.TrimSpace(d.Zone)
	if zone != "" && strings.ContainsAny(zone, "/ \t\r\n") {
		return nil, &cloud.CloudError{
			Kind:    cloud.ErrInvalidConfig,
			Message: fmt.Sprintf("缓存数据盘可用区无效：%q", zone),
		}
	}
	name := strings.TrimSpace(d.Name)
	providerRef := strings.TrimSpace(d.ProviderRef)
	if providerRef != "" {
		if strings.ContainsAny(providerRef, " \t\r\n") {
			return nil, &cloud.CloudError{
				Kind:    cloud.ErrInvalidConfig,
				Message: fmt.Sprintf("缓存数据盘 provider_ref 无效：%q", providerRef),
			}
		}
		refZone, refName := parseDiskRef(providerRef)
		if zone != "" && refZone != "" && zone != refZone {
			return nil, &cloud.CloudError{
				Kind:    cloud.ErrInvalidConfig,
				Message: fmt.Sprintf("缓存数据盘 zone（%s）与 provider_ref 所属可用区（%s）不一致", zone, refZone),
			}
		}
		resolvedZone := cmp.Or(zone, refZone)
		if resolvedZone == "" {
			return nil, &cloud.CloudError{
				Kind:    cloud.ErrInvalidConfig,
				Message: "复用缓存数据盘需要提供有效的 zone 或 provider_ref",
			}
		}
		return &resolvedCacheDisk{
			reuse:       true,
			name:        cmp.Or(name, refName),
			zone:        resolvedZone,
			providerRef: providerRef,
			deviceName:  deviceName,
		}, nil
	}
	if name == "" || strings.ContainsAny(name, "/ \t\r\n") {
		return nil, &cloud.CloudError{
			Kind:    cloud.ErrInvalidConfig,
			Message: fmt.Sprintf("新建缓存数据盘缺少有效的 name：%q", d.Name),
		}
	}
	if d.SizeGB <= 0 {
		return nil, &cloud.CloudError{
			Kind:    cloud.ErrInvalidConfig,
			Message: "新建缓存数据盘的 size_gb 必须大于 0",
		}
	}
	diskType := cmp.Or(strings.TrimSpace(d.DiskType), tpl.EffectiveCacheDiskType())
	if strings.ContainsAny(diskType, " \t\r\n") {
		return nil, &cloud.CloudError{
			Kind:    cloud.ErrInvalidConfig,
			Message: fmt.Sprintf("新建缓存数据盘 disk_type 无效：%q", diskType),
		}
	}
	return &resolvedCacheDisk{
		reuse:      false,
		name:       name,
		zone:       zone,
		deviceName: deviceName,
		sizeGB:     d.SizeGB,
		diskType:   diskType,
	}, nil
}

func resolveCreateZones(spec cloud.CreateSpec, tpl TemplateConfig, cacheDisk *resolvedCacheDisk) ([]string, error) {
	if cacheDisk != nil && (cacheDisk.reuse || cacheDisk.zone != "") {
		return []string{cacheDisk.zone}, nil
	}
	if len(spec.CandidateZones) > 0 {
		return normalizeZones(spec.CandidateZones)
	}
	return tpl.Zones, nil
}

func isValidDeviceName(name string) bool {
	if name == "" || len(name) > maxGCPLabelLen {
		return false
	}
	for i := range len(name) {
		ch := name[i]
		isAlpha := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
		isDigit := ch >= '0' && ch <= '9'
		if !isAlpha && !isDigit && ch != '-' && ch != '_' {
			return false
		}
	}
	return true
}

func resolveDiskType(diskType, zone string) string {
	if strings.Contains(diskType, "/") {
		return diskType
	}
	return fmt.Sprintf("zones/%s/diskTypes/%s", zone, diskType)
}

func (p *provider) buildInsertPayload(
	spec cloud.CreateSpec,
	tpl TemplateConfig,
	zone string,
	labels map[string]string,
	metaKey, script string,
	cacheDisk *resolvedCacheDisk,
) insertInstanceRequest {
	machineType := tpl.MachineType
	if !strings.Contains(machineType, "/") {
		machineType = fmt.Sprintf("zones/%s/machineTypes/%s", zone, machineType)
	}
	nic := networkInterface{
		Network:    p.cfg.Network,
		Subnetwork: resolveSubnetwork(p.cfg.Subnetwork, zone),
	}
	if tpl.HasExternalIP() {
		nic.AccessConfigs = []accessConfig{{
			Type:        "ONE_TO_ONE_NAT",
			Name:        "External NAT",
			NetworkTier: tpl.EffectiveNetworkTier(),
		}}
	}

	disks := []attachedDisk{{
		Boot:       true,
		AutoDelete: true,
		InitializeParams: &diskInitializeParams{
			SourceImage: tpl.Image,
			DiskSizeGB:  tpl.DiskSizeGB,
			DiskType:    resolveDiskType(tpl.DiskType, zone),
		},
	}}
	if cacheDisk != nil {
		if cacheDisk.reuse {
			disks = append(disks, attachedDisk{
				Type:       "PERSISTENT",
				Boot:       false,
				AutoDelete: false,
				DeviceName: cacheDisk.deviceName,
				Mode:       "READ_WRITE",
				Source:     cacheDisk.providerRef,
			})
		} else {
			diskLabels := maps.Clone(labels)
			diskLabels[labelDiskRole] = labelDiskRoleCache
			disks = append(disks, attachedDisk{
				Type:       "PERSISTENT",
				Boot:       false,
				AutoDelete: false,
				DeviceName: cacheDisk.deviceName,
				Mode:       "READ_WRITE",
				InitializeParams: &diskInitializeParams{
					DiskName:   cacheDisk.name,
					DiskSizeGB: cacheDisk.sizeGB,
					DiskType:   resolveDiskType(cacheDisk.diskType, zone),
					Labels:     diskLabels,
				},
			})
		}
	}

	req := insertInstanceRequest{
		Name:              spec.Name,
		MachineType:       machineType,
		Labels:            labels,
		Disks:             disks,
		NetworkInterfaces: []networkInterface{nic},
		Metadata: &instanceMetadata{
			Items: []metadataItem{{Key: metaKey, Value: script}},
		},
	}
	if len(tpl.NetworkTags) > 0 {
		req.Tags = &networkTagsPayload{Items: tpl.NetworkTags}
	}
	if p.cfg.ServiceAccountEmail != "" {
		req.ServiceAccounts = []instanceServiceAccount{{
			Email:  p.cfg.ServiceAccountEmail,
			Scopes: []string{"https://www.googleapis.com/auth/cloud-platform"},
		}}
	}
	if spec.Spot {
		req.Scheduling = &instanceSchedulingConfig{
			ProvisioningModel:         "SPOT",
			InstanceTerminationAction: "DELETE",
			OnHostMaintenance:         "TERMINATE",
			AutomaticRestart:          false,
		}
	}
	return req
}

func resolveSubnetwork(subnetwork, zone string) string {
	if subnetwork == "" || strings.Contains(subnetwork, "/") {
		return subnetwork
	}
	if idx := strings.LastIndex(zone, "-"); idx > 0 {
		return fmt.Sprintf("regions/%s/subnetworks/%s", zone[:idx], subnetwork)
	}
	return subnetwork
}

func (p *provider) DeleteInstance(ctx context.Context, spec cloud.DeleteSpec) error {
	zone, name := resolveZoneAndName(spec.Zone, spec.Name, spec.ProviderRef)
	if zone == "" || name == "" {
		return &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "删除实例需要提供有效的 zone 与 name（或 provider_ref）"}
	}
	wantCluster := SanitizeLabel(cmp.Or(spec.ClusterTag, p.cfg.ClusterTag, cloud.DefaultClusterTag))
	if wantCluster == "" {
		return &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "cluster_tag 清理后为空"}
	}

	endpoint := fmt.Sprintf("%s/compute/v1/projects/%s/zones/%s/instances/%s",
		p.apiURL, url.PathEscape(p.cfg.ProjectID), url.PathEscape(zone), url.PathEscape(name))

	// 删除前强制 GET 核验标签，防止误删非 Kiln 或其他集群的虚拟机。
	status, body, err := p.doJSON(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return nil
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return classifyComputeError(status, body, fmt.Sprintf("查询待删除实例 %s 失败", name))
	}

	var inst gcpInstanceResource
	if err := json.Unmarshal(body, &inst); err != nil {
		return &cloud.CloudError{Kind: cloud.ErrTransient, Message: "解析待删除实例详情失败", Err: err}
	}
	if inst.Labels[labelManagedBy] != labelManagedByValue || inst.Labels[labelCluster] != wantCluster {
		return &cloud.CloudError{
			Kind: cloud.ErrInvalidConfig,
			Message: fmt.Sprintf("拒绝删除实例 %s（zone=%s）：标签不满足安全校验（期望 %s=%s 且 %s=%s，实际 %s=%q、%s=%q）",
				name, zone,
				labelManagedBy, labelManagedByValue, labelCluster, wantCluster,
				labelManagedBy, inst.Labels[labelManagedBy], labelCluster, inst.Labels[labelCluster]),
		}
	}

	delStatus, delBody, err := p.doJSON(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	if delStatus == http.StatusNotFound {
		return nil
	}
	if delStatus < http.StatusOK || delStatus >= http.StatusMultipleChoices {
		return classifyComputeError(delStatus, delBody, fmt.Sprintf("删除实例 %s 失败", name))
	}
	delAction := "删除实例 " + name
	op, err := parseZoneOperation(delBody, delAction)
	if err != nil {
		return err
	}
	if op.Status != "" && !strings.EqualFold(op.Status, "DONE") {
		if strings.TrimSpace(op.Name) == "" && op.SelfLink == "" {
			return p.waitResourceAbsent(ctx, endpoint, "实例 "+name)
		}
		op, err = p.waitZoneOperation(ctx, zone, op, delAction)
		if err != nil {
			if errors.Is(err, errOperationNotFound) {
				return p.waitResourceAbsent(ctx, endpoint, "实例 "+name)
			}
			return err
		}
	}
	if _, opErr := classifyZoneOpError(zone, op, delAction); opErr != nil {
		if cloud.IsKind(opErr, cloud.ErrNotFound) {
			return nil
		}
		return opErr
	}
	return nil
}

func (p *provider) ListInstances(ctx context.Context, filter cloud.ListFilter) ([]cloud.RemoteInstance, error) {
	clusterTag := SanitizeLabel(cmp.Or(filter.ClusterTag, p.cfg.ClusterTag, cloud.DefaultClusterTag))
	if clusterTag == "" {
		return nil, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "cluster_tag 清理后为空"}
	}
	gcpFilter := fmt.Sprintf("labels.%s=%s AND labels.%s=%s",
		labelManagedBy, labelManagedByValue, labelCluster, clusterTag)

	base := fmt.Sprintf("%s/compute/v1/projects/%s/aggregated/instances",
		p.apiURL, url.PathEscape(p.cfg.ProjectID))

	var out []cloud.RemoteInstance
	pageToken := ""
	for {
		q := url.Values{"filter": {gcpFilter}}
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		endpoint := base + "?" + q.Encode()

		status, body, err := p.doJSON(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		if status < http.StatusOK || status >= http.StatusMultipleChoices {
			return nil, classifyComputeError(status, body, "列举 GCP 托管实例失败")
		}
		var page aggregatedInstancesResponse
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, &cloud.CloudError{Kind: cloud.ErrTransient, Message: "解析 GCP 实例列表失败", Err: err}
		}
		for scopeKey, scoped := range page.Items {
			fallbackZone := lastPathSegment(scopeKey)
			for _, inst := range scoped.Instances {
				zone := cmp.Or(lastPathSegment(inst.Zone), fallbackZone)
				var createdAt time.Time
				if inst.CreationTimestamp != "" {
					if ts, err := time.Parse(time.RFC3339Nano, inst.CreationTimestamp); err == nil {
						createdAt = ts
					}
				}
				ref := cmp.Or(inst.SelfLink, fmt.Sprintf("projects/%s/zones/%s/instances/%s", p.cfg.ProjectID, zone, inst.Name))
				out = append(out, cloud.RemoteInstance{
					Name:        inst.Name,
					Zone:        zone,
					ProviderRef: ref,
					Status:      inst.Status,
					Labels:      maps.Clone(inst.Labels),
					CreatedAt:   createdAt,
				})
			}
		}
		if page.NextPageToken == "" {
			break
		}
		pageToken = page.NextPageToken
	}

	slices.SortFunc(out, func(a, b cloud.RemoteInstance) int {
		if c := strings.Compare(a.Zone, b.Zone); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

func resolveZoneAndName(zone, name, providerRef string) (resolvedZone, resolvedName string) {
	resolvedZone = strings.TrimSpace(zone)
	resolvedName = strings.TrimSpace(name)
	if resolvedZone != "" && resolvedName != "" {
		return resolvedZone, resolvedName
	}
	refZone, refName := parseInstanceRef(providerRef)
	return cmp.Or(resolvedZone, refZone), cmp.Or(resolvedName, refName)
}

func parseInstanceRef(ref string) (zone, name string) {
	parts := strings.Split(strings.TrimSpace(ref), "/")
	for i := range len(parts) - 1 {
		switch parts[i] {
		case "zones":
			zone = parts[i+1]
		case "instances":
			name = parts[i+1]
		}
	}
	return zone, name
}
