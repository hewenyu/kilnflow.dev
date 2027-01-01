package web

import (
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/server/admin"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/autoscale"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

type providerFormData struct {
	id                int64
	name              string
	kind              string
	enabled           bool
	maxInst           int
	maxIdleCacheDisks *int
	clearMaxIdleDisks bool
	projectID         string
	network           string
	subnetwork        string
	clusterTag        string
	creds             []byte
}

func readProviderForm(r *http.Request) (*formState, providerFormData) {
	f := newForm()
	f.Values["form_kind"] = "provider"
	var data providerFormData
	for _, k := range []string{"id", "name", "kind", "enabled", "max_instances", "max_idle_cache_disks", "project_id", "network", "subnetwork", "cluster_tag"} {
		f.Values[k] = strings.TrimSpace(lastFormValue(r, k))
	}
	if rawID := f.Values["id"]; rawID != "" {
		id, err := strconv.ParseInt(rawID, 10, 64)
		if err != nil || id <= 0 {
			f.failText("id", message(msgAutoscalingErrProviderID))
		} else {
			data.id = id
		}
	}
	data.name = f.Values["name"]
	if data.name == "" {
		f.failText("name", message(msgAutoscalingErrProviderName))
	}
	data.kind = f.Values["kind"]
	if data.kind == "" {
		data.kind = string(cloud.KindGCP)
		f.Values["kind"] = data.kind
	}
	data.enabled = parseBoolDefault(f.Values["enabled"], true)
	data.maxInst = parseIntField(f, "max_instances", admin.DefaultProviderMaxInstances, 0)
	data.maxIdleCacheDisks, data.clearMaxIdleDisks = parseOptionalNonNegIntField(f, "max_idle_cache_disks")
	data.projectID = f.Values["project_id"]
	data.network = f.Values["network"]
	data.subnetwork = f.Values["subnetwork"]
	data.clusterTag = f.Values["cluster_tag"]
	if rawCreds := strings.TrimSpace(r.PostFormValue("credentials_json")); rawCreds != "" {
		data.creds = []byte(rawCreds)
	}
	return f, data
}

type templateFormData struct {
	id                        int64
	providerID                int64
	name                      string
	pool                      string
	scaleMode                 autoscale.ScaleMode
	platforms                 []string
	executors                 []string
	cpu                       float64
	memoryBytes               int64
	spot                      bool
	hourlyCostUSD             float64
	osLicensePerVCPUHourlyUSD float64
	diskGBMonthlyUSD          float64
	ephemeralIPHourlyUSD      float64
	minBillingSeconds         int
	priority                  int
	maxInstances              int
	queueGraceSeconds         int
	idleTimeoutSeconds        int
	firstIdleTimeoutSeconds   int
	fastIdleTimeoutSeconds    *int
	maxLifetimeSeconds        int
	machineType               string
	image                     string
	diskSizeGB                int64
	diskType                  string
	cacheDiskEnabled          bool
	cacheDiskSizeGB           int
	cacheDiskType             string
	zones                     []string
	externalIP                bool
	networkTier               string
	setNetworkTier            bool
	runnerDownload            string
}

func readTemplateForm(r *http.Request) (*formState, templateFormData) {
	f := newForm()
	f.Values["form_kind"] = "template"
	var data templateFormData
	fields := []string{
		"id", "provider_id", "name", "pool", "scale_mode", "platforms", "executors",
		"cpu", "memory_gib", "spot", "hourly_cost_usd",
		"os_license_per_vcpu_hourly_usd", "disk_gb_monthly_usd", "ephemeral_ip_hourly_usd", "min_billing_seconds",
		"priority", "max_instances",
		"queue_grace_seconds", "idle_timeout_seconds", "first_idle_timeout_seconds", "fast_idle_timeout_seconds", "max_lifetime_seconds",
		"machine_type", "image", "disk_size_gb", "disk_type",
		"cache_disk_enabled", "cache_disk_size_gb", "cache_disk_type",
		"zones", "external_ip", "network_tier", "runner_download_url",
	}
	for _, k := range fields {
		f.Values[k] = strings.TrimSpace(lastFormValue(r, k))
	}
	readTemplateIdentityFields(f, &data)
	readTemplateCapacityAndCostFields(f, &data)
	readTemplateRuntimeFields(f, &data)
	return f, data
}

func readTemplateIdentityFields(f *formState, data *templateFormData) {
	if rawID := f.Values["id"]; rawID != "" {
		id, err := strconv.ParseInt(rawID, 10, 64)
		if err != nil || id <= 0 {
			f.failText("id", message(msgAutoscalingErrTemplateID))
		} else {
			data.id = id
		}
	}
	provID, err := strconv.ParseInt(f.Values["provider_id"], 10, 64)
	if err != nil || provID <= 0 {
		f.failText("provider_id", message(msgAutoscalingErrProviderRequired))
	}
	name := f.Values["name"]
	if name == "" {
		f.failText("name", message(msgAutoscalingErrTemplateName))
	}
	pool := f.Values["pool"]
	if pool == "" {
		pool = store.DefaultPool
		f.Values["pool"] = pool
	}
	mode := autoscale.ScaleMode(f.Values["scale_mode"])
	if mode == "" {
		mode = autoscale.ScaleModeAuto
		f.Values["scale_mode"] = string(mode)
	}
	if !admin.ValidScaleMode(mode) {
		f.failText("scale_mode", message(msgAutoscalingErrScaleMode))
	}
	platforms := splitList(f.Values["platforms"])
	if len(platforms) == 0 {
		f.failText("platforms", message(msgAutoscalingErrPlatformsReq))
	}
	executors := splitList(f.Values["executors"])
	if len(executors) == 0 {
		f.failText("executors", message(msgAutoscalingErrExecutorsReq))
	}

	data.providerID = provID
	data.name = name
	data.pool = pool
	data.scaleMode = mode
	data.platforms = platforms
	data.executors = executors
}

func readTemplateCapacityAndCostFields(f *formState, data *templateFormData) {
	data.cpu = parsePositiveFloatField(f, "cpu", msgAutoscalingErrCPUPositive)
	memGiB := parsePositiveFloatField(f, "memory_gib", msgAutoscalingErrMemoryPositive)
	data.memoryBytes = int64(math.Round(memGiB * float64(bytesPerGiB)))
	data.hourlyCostUSD = parseNonNegFloatField(f, "hourly_cost_usd", 0)
	data.osLicensePerVCPUHourlyUSD = parseNonNegFloatField(f, "os_license_per_vcpu_hourly_usd", 0)
	data.diskGBMonthlyUSD = parseNonNegFloatField(f, "disk_gb_monthly_usd", 0)
	data.ephemeralIPHourlyUSD = parseNonNegFloatField(f, "ephemeral_ip_hourly_usd", 0)
	data.minBillingSeconds = parseIntField(f, "min_billing_seconds", admin.DefaultTemplateMinBillingSec, 0)
	data.priority = parseIntField(f, "priority", admin.DefaultTemplatePriority, math.MinInt32)
	data.maxInstances = parseIntField(f, "max_instances", admin.DefaultTemplateMaxInstances, 0)
	data.spot = parseBoolDefault(f.Values["spot"], true)
}

func readTemplateRuntimeFields(f *formState, data *templateFormData) {
	data.queueGraceSeconds = parseIntField(f, "queue_grace_seconds", admin.DefaultTemplateQueueGraceSec, 0)
	data.idleTimeoutSeconds = parseIntField(f, "idle_timeout_seconds", admin.DefaultTemplateIdleTimeoutSec, admin.MinIdleTimeoutSec)
	data.firstIdleTimeoutSeconds = parseIntField(f, "first_idle_timeout_seconds", admin.DefaultTemplateFirstIdleSec, admin.MinIdleTimeoutSec)
	data.fastIdleTimeoutSeconds = parseFastIdleField(f, data.idleTimeoutSeconds)
	data.maxLifetimeSeconds = parseIntField(f, "max_lifetime_seconds", admin.DefaultTemplateMaxLifetimeSec, admin.MinMaxLifetimeSec)
	data.machineType = f.Values["machine_type"]
	data.image = f.Values["image"]
	data.diskSizeGB = int64(parseIntField(f, "disk_size_gb", admin.DefaultTemplateDiskSizeGB, 0))
	diskType := f.Values["disk_type"]
	if diskType == "" {
		diskType = admin.DefaultTemplateDiskType
	}
	data.diskType = diskType
	data.cacheDiskEnabled = parseBoolDefault(f.Values["cache_disk_enabled"], false)
	data.cacheDiskSizeGB = parseCacheDiskSizeField(f, data.cacheDiskEnabled)
	data.cacheDiskType = f.Values["cache_disk_type"]
	data.zones = splitList(f.Values["zones"])
	data.externalIP = parseBoolDefault(f.Values["external_ip"], true)
	data.networkTier, data.setNetworkTier = parseNetworkTierField(f)
	data.runnerDownload = f.Values["runner_download_url"]
}

func lastFormValue(r *http.Request, key string) string {
	vals := r.PostForm[key]
	if len(vals) == 0 {
		return ""
	}
	return vals[len(vals)-1]
}

func parseStrictBool(raw string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1":
		return true, true
	case "false", "0":
		return false, true
	default:
		return false, false
	}
}

func parseBoolDefault(raw string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1", "on":
		return true
	case "false", "0", "off":
		return false
	default:
		return def
	}
}

func parseOptionalNonNegIntField(f *formState, key string) (*int, bool) {
	raw := f.Values[key]
	if raw == "" || strings.EqualFold(raw, "default") || strings.EqualFold(raw, "auto") {
		return nil, true
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		f.failText(key, message(msgAutoscalingErrIntMin, strArg(argName, key), intArg(argMin, 0)))
		return nil, false
	}
	return &v, false
}

func parseIntField(f *formState, key string, def, minVal int) int {
	raw := f.Values[key]
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < minVal {
		f.failText(key, message(msgAutoscalingErrIntMin, strArg(argName, key), intArg(argMin, int64(minVal))))
		return def
	}
	return v
}

func parseCacheDiskSizeField(f *formState, enabled bool) int {
	raw := f.Values["cache_disk_size_gb"]
	if raw == "" {
		if enabled {
			return admin.DefaultTemplateCacheDiskSizeGB
		}
		return 0
	}
	v, err := strconv.Atoi(raw)
	inRange := err == nil && v >= admin.MinTemplateCacheDiskSizeGB && v <= admin.MaxTemplateCacheDiskSizeGB
	if inRange || (!enabled && err == nil && v == 0) {
		return v
	}
	f.failText("cache_disk_size_gb", message(msgAutoscalingErrCacheDiskSize,
		intArg(argMin, admin.MinTemplateCacheDiskSizeGB), intArg(argMax, admin.MaxTemplateCacheDiskSizeGB)))
	return 0
}

func parseFastIdleField(f *formState, idleSec int) *int {
	raw := f.Values["fast_idle_timeout_seconds"]
	if raw == "" {
		return nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || (v != 0 && (v < admin.MinFastIdleTimeoutSec || v > idleSec)) {
		f.failText("fast_idle_timeout_seconds", message(msgAutoscalingErrFastIdle,
			intArg(argMin, admin.MinFastIdleTimeoutSec), intArg(argMax, int64(idleSec))))
		return nil
	}
	return &v
}

func parseNetworkTierField(f *formState) (string, bool) {
	raw := f.Values["network_tier"]
	if raw == "" {
		return "", false
	}
	tier := strings.ToUpper(raw)
	if !admin.ValidNetworkTier(tier) {
		f.failText("network_tier", message(msgAutoscalingErrNetworkTier))
		return "", false
	}
	f.Values["network_tier"] = tier
	return tier, true
}

func parsePositiveFloatField(f *formState, key string, msg msgID) float64 {
	v, err := strconv.ParseFloat(f.Values[key], 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		f.failText(key, message(msg))
		return 0
	}
	return v
}

func parseNonNegFloatField(f *formState, key string, def float64) float64 {
	raw := f.Values[key]
	if raw == "" {
		return def
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		f.failText(key, message(msgAutoscalingErrNonNeg, strArg(argName, key)))
		return def
	}
	return v
}
