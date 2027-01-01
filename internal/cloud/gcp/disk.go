package gcp

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
)

type gcpDiskResource struct {
	Name              string            `json:"name"`
	Zone              string            `json:"zone"`
	SelfLink          string            `json:"selfLink"`
	Status            string            `json:"status"`
	Labels            map[string]string `json:"labels"`
	Users             []string          `json:"users"`
	CreationTimestamp string            `json:"creationTimestamp"`
}

type aggregatedDisksResponse struct {
	Items map[string]struct {
		Disks []gcpDiskResource `json:"disks"`
	} `json:"items"`
	NextPageToken string `json:"nextPageToken"`
}

func createdDiskProviderRef(projectID, zone string, cacheDisk *resolvedCacheDisk) string {
	if cacheDisk == nil {
		return ""
	}
	if cacheDisk.reuse {
		return cacheDisk.providerRef
	}
	return fmt.Sprintf("projects/%s/zones/%s/disks/%s", projectID, zone, cacheDisk.name)
}

func (p *provider) DeleteDisk(ctx context.Context, spec cloud.DeleteDiskSpec) error {
	zone, name := resolveDiskZoneAndName(spec.Zone, spec.Name, spec.ProviderRef)
	if zone == "" || name == "" {
		return &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "删除缓存数据盘需要提供有效的 zone 与 name（或 provider_ref）"}
	}
	wantCluster := SanitizeLabel(cmp.Or(spec.ClusterTag, p.cfg.ClusterTag, cloud.DefaultClusterTag))
	if wantCluster == "" {
		return &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "cluster_tag 清理后为空"}
	}

	endpoint := fmt.Sprintf("%s/compute/v1/projects/%s/zones/%s/disks/%s",
		p.apiURL, url.PathEscape(p.cfg.ProjectID), url.PathEscape(zone), url.PathEscape(name))

	status, body, err := p.doJSON(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return &cloud.CloudError{
			Kind:    cloud.ErrNotFound,
			Message: fmt.Sprintf("待删除缓存数据盘 %s（zone=%s）不存在", name, zone),
		}
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return classifyComputeError(status, body, fmt.Sprintf("查询待删除缓存数据盘 %s 失败", name))
	}

	var disk gcpDiskResource
	if err := json.Unmarshal(body, &disk); err != nil {
		return &cloud.CloudError{Kind: cloud.ErrTransient, Message: "解析待删除缓存数据盘详情失败", Err: err}
	}
	if disk.Labels[labelManagedBy] != labelManagedByValue ||
		disk.Labels[labelCluster] != wantCluster ||
		disk.Labels[labelDiskRole] != labelDiskRoleCache {
		return &cloud.CloudError{
			Kind: cloud.ErrInvalidConfig,
			Message: fmt.Sprintf("拒绝删除磁盘 %s（zone=%s）：标签不满足安全校验（期望 %s=%s、%s=%s 且 %s=%s，实际 %s=%q、%s=%q、%s=%q）",
				name, zone,
				labelManagedBy, labelManagedByValue, labelCluster, wantCluster, labelDiskRole, labelDiskRoleCache,
				labelManagedBy, disk.Labels[labelManagedBy], labelCluster, disk.Labels[labelCluster], labelDiskRole, disk.Labels[labelDiskRole]),
		}
	}
	if len(disk.Users) > 0 {
		return &cloud.CloudError{
			Kind:    cloud.ErrDiskInUse,
			Message: fmt.Sprintf("拒绝删除磁盘 %s（zone=%s）：仍被实例使用（%s）", name, zone, strings.Join(disk.Users, ", ")),
		}
	}

	delStatus, delBody, err := p.doJSON(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	if delStatus == http.StatusNotFound {
		return &cloud.CloudError{
			Kind:    cloud.ErrNotFound,
			Message: fmt.Sprintf("待删除缓存数据盘 %s（zone=%s）不存在", name, zone),
		}
	}
	if delStatus < http.StatusOK || delStatus >= http.StatusMultipleChoices {
		return classifyComputeError(delStatus, delBody, fmt.Sprintf("删除缓存数据盘 %s 失败", name))
	}
	delAction := "删除缓存数据盘 " + name
	op, err := parseZoneOperation(delBody, delAction)
	if err != nil {
		return err
	}
	if op.Status != "" && !strings.EqualFold(op.Status, "DONE") {
		if strings.TrimSpace(op.Name) == "" && op.SelfLink == "" {
			return p.waitResourceAbsent(ctx, endpoint, "缓存数据盘 "+name)
		}
		op, err = p.waitZoneOperation(ctx, zone, op, delAction)
		if err != nil {
			if errors.Is(err, errOperationNotFound) {
				return p.waitResourceAbsent(ctx, endpoint, "缓存数据盘 "+name)
			}
			return err
		}
	}
	if _, opErr := classifyZoneOpError(zone, op, delAction); opErr != nil {
		return opErr
	}
	return nil
}

func (p *provider) ListDisks(ctx context.Context, filter cloud.ListFilter) ([]cloud.RemoteDisk, error) {
	clusterTag := SanitizeLabel(cmp.Or(filter.ClusterTag, p.cfg.ClusterTag, cloud.DefaultClusterTag))
	if clusterTag == "" {
		return nil, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "cluster_tag 清理后为空"}
	}
	gcpFilter := fmt.Sprintf("labels.%s=%s AND labels.%s=%s AND labels.%s=%s",
		labelManagedBy, labelManagedByValue,
		labelCluster, clusterTag,
		labelDiskRole, labelDiskRoleCache)

	base := fmt.Sprintf("%s/compute/v1/projects/%s/aggregated/disks",
		p.apiURL, url.PathEscape(p.cfg.ProjectID))

	var out []cloud.RemoteDisk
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
			return nil, classifyComputeError(status, body, "列举 GCP 托管缓存数据盘失败")
		}
		var page aggregatedDisksResponse
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, &cloud.CloudError{Kind: cloud.ErrTransient, Message: "解析 GCP 缓存数据盘列表失败", Err: err}
		}
		for scopeKey, scoped := range page.Items {
			fallbackZone := lastPathSegment(scopeKey)
			for _, disk := range scoped.Disks {
				zone := cmp.Or(lastPathSegment(disk.Zone), fallbackZone)
				var createdAt time.Time
				if disk.CreationTimestamp != "" {
					if ts, err := time.Parse(time.RFC3339Nano, disk.CreationTimestamp); err == nil {
						createdAt = ts
					}
				}
				ref := cmp.Or(disk.SelfLink, fmt.Sprintf("projects/%s/zones/%s/disks/%s", p.cfg.ProjectID, zone, disk.Name))
				out = append(out, cloud.RemoteDisk{
					Name:        disk.Name,
					Zone:        zone,
					ProviderRef: ref,
					Status:      disk.Status,
					Labels:      maps.Clone(disk.Labels),
					Users:       slices.Clone(disk.Users),
					CreatedAt:   createdAt,
				})
			}
		}
		if page.NextPageToken == "" {
			break
		}
		pageToken = page.NextPageToken
	}

	slices.SortFunc(out, func(a, b cloud.RemoteDisk) int {
		if c := strings.Compare(a.Zone, b.Zone); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

func resolveDiskZoneAndName(zone, name, providerRef string) (resolvedZone, resolvedName string) {
	resolvedZone = strings.TrimSpace(zone)
	resolvedName = strings.TrimSpace(name)
	if resolvedZone != "" && resolvedName != "" {
		return resolvedZone, resolvedName
	}
	refZone, refName := parseDiskRef(providerRef)
	return cmp.Or(resolvedZone, refZone), cmp.Or(resolvedName, refName)
}

func parseDiskRef(ref string) (zone, name string) {
	parts := strings.Split(strings.TrimSpace(ref), "/")
	for i := range len(parts) - 1 {
		switch parts[i] {
		case "zones":
			zone = parts[i+1]
		case "disks":
			name = parts[i+1]
		}
	}
	return zone, name
}
