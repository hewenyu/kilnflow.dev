package main

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

type parsedSubnet struct {
	Project     string
	Region      string
	Name        string
	Canonical   string
	NetProject  string
	NetName     string
	NetCanon    string
	IsDefault   bool
	CandidateOp string
}

func parseDiscoveredSubnets(raw []gcloudSubnetwork, projectID string) []parsedSubnet {
	out := make([]parsedSubnet, 0, len(raw))
	for _, item := range raw {
		region := lastSegment(item.Region)
		subProj := projectID
		subName := strings.TrimSpace(item.Name)
		subCanon := ""
		if item.SelfLink != "" {
			if p, r, n, c, bare, err := normalizeSubnetworkRef(item.SelfLink, projectID); err == nil && !bare {
				subProj, region, subName, subCanon = p, r, n, c
			}
		}
		if subCanon == "" && region != "" && subName != "" {
			subCanon = "regions/" + region + "/subnetworks/" + subName
		}
		if subName == "" || region == "" {
			continue
		}
		netProj, netName, netCanon, err := normalizeNetworkRef(item.Network, projectID)
		if err != nil {
			netProj, netName, netCanon = projectID, "default", defaultGCPNetworkRef
		}
		isDef := netName == "default" && netProj == projectID
		out = append(out, parsedSubnet{
			Project:     subProj,
			Region:      region,
			Name:        subName,
			Canonical:   subCanon,
			NetProject:  netProj,
			NetName:     netName,
			NetCanon:    netCanon,
			IsDefault:   isDef,
			CandidateOp: fmt.Sprintf("--region %s --network %s --subnet %s", region, netCanon, subCanon),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CandidateOp < out[j].CandidateOp
	})
	return out
}

func subnetCandidates(subs []parsedSubnet) []string {
	out := make([]string, 0, len(subs))
	for _, s := range subs {
		if !slices.Contains(out, s.CandidateOp) {
			out = append(out, s.CandidateOp)
		}
	}
	return out
}

func uniqueRegions(subs []parsedSubnet) []string {
	var out []string
	for _, s := range subs {
		if s.Region != "" && !slices.Contains(out, s.Region) {
			out = append(out, s.Region)
		}
	}
	sort.Strings(out)
	return out
}

type networkResolution struct {
	Region     gcpFieldValue
	Zone       gcpFieldValue
	Network    gcpFieldValue
	Subnetwork gcpFieldValue
}

func resolveNetworkAndSubnet(
	opts *gcpImportOptions,
	projectID string,
	cfgRegion, cfgZone string,
	networks []gcloudNetwork,
	rawSubnets []gcloudSubnetwork,
	listedSubnets bool,
) (networkResolution, *gcpBlockError) {
	res := networkResolution{}

	if opts.zone != "" && zoneToRegion(opts.zone) == "" {
		return res, &gcpBlockError{
			Code:      "invalid_zone",
			Message:   fmt.Sprintf("无效的 --zone 格式 %q，期望类似 asia-east1-b", opts.zone),
			NextSteps: []string{"请传入有效的 GCP 可用区名称（如 --zone asia-east1-b）"},
		}
	}
	if opts.region != "" && opts.zone != "" && zoneToRegion(opts.zone) != opts.region {
		return res, &gcpBlockError{
			Code:       "region_zone_conflict",
			Message:    fmt.Sprintf("显式指定的 --region %s 与 --zone %s 所属区域不一致", opts.region, opts.zone),
			Candidates: []string{"--region " + zoneToRegion(opts.zone), "--region " + opts.region},
			NextSteps:  []string{"修正 --region 与 --zone 使其归属同一区域，或仅指定 --region"},
		}
	}

	switch {
	case opts.region != "":
		res.Region = gcpFieldValue{Value: opts.region, Source: sourceFlag}
	case opts.zone != "":
		res.Region = gcpFieldValue{Value: zoneToRegion(opts.zone), Source: sourceFlag}
	case cfgRegion != "":
		res.Region = gcpFieldValue{Value: cfgRegion, Source: sourceGcloudConfig}
	case cfgZone != "":
		res.Region = gcpFieldValue{Value: zoneToRegion(cfgZone), Source: sourceGcloudConfig}
	}

	switch {
	case opts.zone != "":
		res.Zone = gcpFieldValue{Value: opts.zone, Source: sourceFlag}
	case cfgZone != "" && (res.Region.Value == "" || zoneToRegion(cfgZone) == res.Region.Value):
		res.Zone = gcpFieldValue{Value: cfgZone, Source: sourceGcloudConfig}
	}

	subnets := parseDiscoveredSubnets(rawSubnets, projectID)

	if opts.subnet != "" {
		return resolveExplicitSubnet(opts, projectID, res, subnets, listedSubnets)
	}
	if opts.network != "" {
		return resolveExplicitNetwork(opts, projectID, res, networks, subnets)
	}
	return resolveDiscoveredNetwork(projectID, res, networks, subnets)
}

func matchExplicitSubnet(
	opts *gcpImportOptions,
	projectID string,
	res networkResolution,
	subnets []parsedSubnet,
	listedSubnets bool,
) (chosen *parsedSubnet, subRegion, subCanon string, block *gcpBlockError) {
	subProj, region, subName, canon, bare, err := normalizeSubnetworkRef(opts.subnet, projectID)
	if err != nil {
		return nil, "", "", &gcpBlockError{Code: "invalid_subnetwork", Message: err.Error()}
	}
	explicitRegion := opts.region
	if explicitRegion == "" && res.Region.Source == sourceFlag {
		explicitRegion = res.Region.Value
	}
	var matched []parsedSubnet
	for _, s := range subnets {
		if bare {
			if s.Name == subName && (explicitRegion == "" || s.Region == explicitRegion) {
				matched = append(matched, s)
			}
			continue
		}
		if s.Canonical == canon || (s.Project == subProj && s.Region == region && s.Name == subName) {
			matched = append(matched, s)
		}
	}
	if len(matched) > 1 {
		cands := subnetCandidates(matched)
		return nil, "", "", &gcpBlockError{
			Code:       "ambiguous_subnet",
			Message:    fmt.Sprintf("子网名 %q 命中多个区域，请指定完整子网路径或同时传 --region", opts.subnet),
			Candidates: cands,
			NextSteps:  []string{"选择候选项后重试：kiln cloud gcp import --from-gcloud --dry-run --json " + cands[0]},
		}
	}
	if len(matched) == 1 {
		return &matched[0], matched[0].Region, matched[0].Canonical, nil
	}
	if !bare {
		if listedSubnets && subProj == projectID && len(subnets) > 0 {
			return nil, "", "", &gcpBlockError{
				Code:       "subnet_not_found",
				Message:    fmt.Sprintf("项目 %s 中未找到子网 %q", projectID, canon),
				Candidates: subnetCandidates(subnets),
				NextSteps:  []string{"从候选项中选择已存在的子网，或检查 Shared VPC 宿主项目路径 projects/<host-project>/regions/<region>/subnetworks/<name>"},
			}
		}
		return nil, region, canon, nil
	}
	if listedSubnets && len(subnets) > 0 {
		return nil, "", "", &gcpBlockError{
			Code:       "subnet_not_found",
			Message:    fmt.Sprintf("项目 %s 中未找到名为 %q 的子网", projectID, opts.subnet),
			Candidates: subnetCandidates(subnets),
			NextSteps:  []string{"从候选项中选择子网或传入完整路径 regions/<region>/subnetworks/<name>"},
		}
	}
	if res.Region.Value == "" {
		return nil, "", "", &gcpBlockError{
			Code:      "missing_region",
			Message:   fmt.Sprintf("子网 %q 未包含区域前缀且未确定区域", opts.subnet),
			NextSteps: []string{"补充 --region <region> 或使用 --subnet regions/<region>/subnetworks/" + opts.subnet},
		}
	}
	return nil, res.Region.Value, "regions/" + res.Region.Value + "/subnetworks/" + subName, nil
}

func resolveExplicitSubnet(
	opts *gcpImportOptions,
	projectID string,
	res networkResolution,
	subnets []parsedSubnet,
	listedSubnets bool,
) (networkResolution, *gcpBlockError) {
	chosen, subRegion, subCanon, block := matchExplicitSubnet(opts, projectID, res, subnets, listedSubnets)
	if block != nil {
		return res, block
	}

	if subRegion != "" && res.Region.Value != "" && subRegion != res.Region.Value {
		if opts.region != "" || opts.zone != "" {
			return res, &gcpBlockError{
				Code:       "region_subnet_conflict",
				Message:    fmt.Sprintf("显式指定的区域 %s 与子网 %s 所属区域 %s 冲突", res.Region.Value, subCanon, subRegion),
				Candidates: []string{fmt.Sprintf("--region %s --subnet %s", subRegion, subCanon)},
				NextSteps:  []string{fmt.Sprintf("使用子网所在区域重试：kiln cloud gcp import --from-gcloud --dry-run --json --region %s --subnet %s", subRegion, subCanon)},
			}
		}
		res.Region = gcpFieldValue{Value: subRegion, Source: sourceFlag}
		if res.Zone.Source == sourceGcloudConfig && zoneToRegion(res.Zone.Value) != subRegion {
			res.Zone = gcpFieldValue{}
		}
	} else if res.Region.Value == "" && subRegion != "" {
		res.Region = gcpFieldValue{Value: subRegion, Source: sourceFlag}
	}

	res.Subnetwork = gcpFieldValue{Value: subCanon, Source: sourceFlag}
	switch {
	case opts.network != "":
		_, _, netCanon, nerr := normalizeNetworkRef(opts.network, projectID)
		if nerr != nil {
			return res, &gcpBlockError{Code: "invalid_network", Message: nerr.Error()}
		}
		if chosen != nil && chosen.NetCanon != netCanon {
			return res, &gcpBlockError{
				Code:       "network_subnet_conflict",
				Message:    fmt.Sprintf("子网 %s 归属于网络 %s，与显式指定的 --network %s 冲突", subCanon, chosen.NetCanon, netCanon),
				Candidates: []string{chosen.CandidateOp},
				NextSteps:  []string{"修正网络参数后重试：kiln cloud gcp import --from-gcloud --dry-run --json " + chosen.CandidateOp},
			}
		}
		res.Network = gcpFieldValue{Value: netCanon, Source: sourceFlag}
	case chosen != nil:
		res.Network = gcpFieldValue{Value: chosen.NetCanon, Source: sourceGcloudDiscovery}
	default:
		res.Network = gcpFieldValue{Value: defaultGCPNetworkRef, Source: sourceDefault}
	}
	return res, nil
}

func resolveExplicitNetwork(
	opts *gcpImportOptions,
	projectID string,
	res networkResolution,
	networks []gcloudNetwork,
	subnets []parsedSubnet,
) (networkResolution, *gcpBlockError) {
	_, netName, netCanon, err := normalizeNetworkRef(opts.network, projectID)
	if err != nil {
		return res, &gcpBlockError{Code: "invalid_network", Message: err.Error()}
	}
	res.Network = gcpFieldValue{Value: netCanon, Source: sourceFlag}

	var netSubs []parsedSubnet
	for _, s := range subnets {
		if s.NetCanon == netCanon || s.NetName == netName {
			netSubs = append(netSubs, s)
		}
	}
	if len(netSubs) == 0 {
		if netName != "default" {
			autoCreate := false
			for _, n := range networks {
				if n.Name == netName && n.AutoCreateSubnetworks {
					autoCreate = true
				}
			}
			if !autoCreate && len(networks) > 0 {
				return res, &gcpBlockError{
					Code:      "subnet_not_found",
					Message:   fmt.Sprintf("自定义 VPC %s 下未发现可用子网，请先创建子网或显式传入 --subnet", netCanon),
					NextSteps: []string{"通过 --subnet regions/<region>/subnetworks/<name> 显式指定子网"},
				}
			}
		}
		return res, nil
	}

	return pickSubnetFromPool(res, netSubs, "网络 "+netCanon)
}

func resolveDiscoveredNetwork(
	projectID string,
	res networkResolution,
	networks []gcloudNetwork,
	subnets []parsedSubnet,
) (networkResolution, *gcpBlockError) {
	var customSubnets []parsedSubnet
	var defaultSubnets []parsedSubnet
	for _, s := range subnets {
		if s.IsDefault {
			defaultSubnets = append(defaultSubnets, s)
		} else {
			customSubnets = append(customSubnets, s)
		}
	}

	if len(customSubnets) > 0 {
		picked, block := pickSubnetFromPool(res, customSubnets, "项目专用 VPC 子网")
		if block != nil {
			return res, block
		}
		return picked, nil
	}

	var customNets []gcloudNetwork
	for _, n := range networks {
		if n.Name != "" && n.Name != "default" {
			customNets = append(customNets, n)
		}
	}
	if len(customNets) > 0 {
		cands := make([]string, 0, len(customNets))
		for _, n := range customNets {
			cands = append(cands, "--network global/networks/"+n.Name)
		}
		sort.Strings(cands)
		if len(customNets) == 1 && customNets[0].AutoCreateSubnetworks {
			res.Network = gcpFieldValue{Value: "global/networks/" + customNets[0].Name, Source: sourceGcloudDiscovery}
			return res, nil
		}
		return res, &gcpBlockError{
			Code:       "ambiguous_network",
			Message:    fmt.Sprintf("项目 %s 存在自定义 VPC 但未发现对应子网，避免误选 default 网络", projectID),
			Candidates: cands,
			NextSteps:  []string{"请显式指定 --network 与 --subnet，或若确认使用默认网络请显式传 --network default"},
		}
	}

	res.Network = gcpFieldValue{Value: defaultGCPNetworkRef, Source: sourceDefault}
	if res.Region.Value != "" {
		for _, s := range defaultSubnets {
			if s.Region == res.Region.Value {
				res.Subnetwork = gcpFieldValue{Value: s.Canonical, Source: sourceGcloudDiscovery}
				break
			}
		}
	}
	return res, nil
}

func pickSubnetFromPool(res networkResolution, pool []parsedSubnet, label string) (networkResolution, *gcpBlockError) {
	if res.Region.Value != "" {
		var inRegion []parsedSubnet
		for _, s := range pool {
			if s.Region == res.Region.Value {
				inRegion = append(inRegion, s)
			}
		}
		if len(inRegion) == 0 {
			cands := subnetCandidates(pool)
			regions := uniqueRegions(pool)
			return res, &gcpBlockError{
				Code: "region_subnet_conflict",
				Message: fmt.Sprintf("活动默认区域 %s（来源：%s）与%s所在区域（%s）冲突，已阻止回退至 default 网络",
					res.Region.Value, res.Region.Source, label, strings.Join(regions, ", ")),
				Candidates: cands,
				NextSteps: []string{
					"按目标子网所在区域显式重试：kiln cloud gcp import --from-gcloud --dry-run --json " + cands[0],
				},
			}
		}
		if len(inRegion) > 1 {
			cands := subnetCandidates(inRegion)
			return res, &gcpBlockError{
				Code:       "ambiguous_subnet",
				Message:    fmt.Sprintf("区域 %s 内发现 %d 个候选子网，需要显式选择", res.Region.Value, len(inRegion)),
				Candidates: cands,
				NextSteps:  []string{"选择目标子网后重试：kiln cloud gcp import --from-gcloud --dry-run --json " + cands[0]},
			}
		}
		chosen := inRegion[0]
		if res.Network.Value == "" {
			res.Network = gcpFieldValue{Value: chosen.NetCanon, Source: sourceGcloudDiscovery}
		}
		res.Subnetwork = gcpFieldValue{Value: chosen.Canonical, Source: sourceGcloudDiscovery}
		return res, nil
	}

	if len(pool) > 1 {
		cands := subnetCandidates(pool)
		return res, &gcpBlockError{
			Code:       "ambiguous_subnet",
			Message:    fmt.Sprintf("发现 %d 个候选子网且未确定区域，需要显式指定 --region 与 --subnet", len(pool)),
			Candidates: cands,
			NextSteps:  []string{"选择目标子网后重试：kiln cloud gcp import --from-gcloud --dry-run --json " + cands[0]},
		}
	}
	chosen := pool[0]
	res.Region = gcpFieldValue{Value: chosen.Region, Source: sourceGcloudDiscovery}
	if res.Network.Value == "" {
		res.Network = gcpFieldValue{Value: chosen.NetCanon, Source: sourceGcloudDiscovery}
	}
	res.Subnetwork = gcpFieldValue{Value: chosen.Canonical, Source: sourceGcloudDiscovery}
	return res, nil
}

func resolveServiceAccount(
	explicitSA string,
	projectID string,
	discovered []gcloudServiceAccount,
) (gcpFieldValue, *gcpBlockError) {
	if explicitSA != "" {
		if isDefaultOrManagedSA(explicitSA) {
			return gcpFieldValue{}, &gcpBlockError{
				Code:    "default_service_account_forbidden",
				Message: fmt.Sprintf("禁止使用默认或 Google 托管服务账号 %s 作为 Kiln 控制面身份，请改用专用最小权限服务账号", explicitSA),
				NextSteps: []string{
					fmt.Sprintf("gcloud iam service-accounts create kiln-autoscale --project=%s --display-name=\"Kiln Autoscale\"", projectID),
				},
			}
		}
		return gcpFieldValue{Value: explicitSA, Source: sourceFlag}, nil
	}

	var custom []string
	for _, sa := range discovered {
		if sa.Disabled || strings.TrimSpace(sa.Email) == "" {
			continue
		}
		if isDefaultOrManagedSA(sa.Email) {
			continue
		}
		custom = append(custom, strings.TrimSpace(sa.Email))
	}
	sort.Strings(custom)

	switch len(custom) {
	case 0:
		return gcpFieldValue{}, &gcpBlockError{
			Code:    "service_account_not_found",
			Message: fmt.Sprintf("项目 %s 中未发现可用的专用自定义服务账号（已自动排除默认 Compute/App Engine 高权限账号）", projectID),
			NextSteps: []string{
				fmt.Sprintf("创建专用最小权限服务账号：gcloud iam service-accounts create kiln-autoscale --project=%s --display-name=\"Kiln Autoscale\"", projectID),
				"为该账号授予最小 Compute 权限后重试，或用 --service-account <EMAIL> 显式指定",
			},
		}
	case 1:
		return gcpFieldValue{Value: custom[0], Source: sourceGcloudDiscovery}, nil
	default:
		cands := make([]string, 0, len(custom))
		for _, email := range custom {
			cands = append(cands, "--service-account "+email)
		}
		return gcpFieldValue{}, &gcpBlockError{
			Code:       "ambiguous_service_account",
			Message:    fmt.Sprintf("项目 %s 中发现 %d 个自定义服务账号，请显式指定 Kiln 控制面专用服务账号", projectID, len(custom)),
			Candidates: cands,
			NextSteps:  []string{"指定专用服务账号后重试：kiln cloud gcp import --from-gcloud --dry-run --json " + cands[0]},
		}
	}
}
