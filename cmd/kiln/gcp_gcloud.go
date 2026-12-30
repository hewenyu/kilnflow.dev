package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
)

const (
	sourceFlag            = "flag"
	sourceGcloudConfig    = "gcloud_config"
	sourceGcloudDiscovery = "gcloud_discovery"
	sourceDefault         = "default"

	prereqOK         = "ok"
	prereqMissing    = "missing"
	prereqUnverified = "unverified"
	prereqBlocked    = "blocked"

	defaultGCPNetworkRef = "global/networks/default"
	defaultGCPClusterTag = "kiln"
	defaultGCPMaxInst    = int32(5)
	wifRoleName          = "roles/iam.workloadIdentityUser"
)

var (
	reBearerToken  = regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._\-/+~=]+`)
	reGoogleAccess = regexp.MustCompile(`ya29\.[A-Za-z0-9._\-]+`)
	reGoogleRef    = regexp.MustCompile(`1//[A-Za-z0-9._\-]+`)
	rePrivateKey   = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	reJSONSecret   = regexp.MustCompile(`"(refresh_token|private_key|access_token|id_token|client_secret)"\s*:\s*"[^"]*"`)
)

type gcloudRunner interface {
	Run(ctx context.Context, args ...string) ([]byte, error)
}

type execGcloudRunner struct{}

func (execGcloudRunner) Run(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "gcloud", args...) //nolint:gosec // G702：固定调用本机 gcloud 二进制并传参数数组，不经过 shell
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		return nil, &gcloudExecError{
			Args:   args,
			Stderr: redactGcloudText(strings.TrimSpace(stderr.String())),
			Cause:  err,
		}
	}
	return stdout.Bytes(), nil
}

type gcloudExecError struct {
	Args   []string
	Stderr string
	Cause  error
}

func (e *gcloudExecError) Error() string {
	if e.Stderr != "" {
		return "gcloud 执行失败：" + e.Stderr
	}
	return fmt.Sprintf("gcloud 执行失败：%v", e.Cause)
}

func (e *gcloudExecError) Unwrap() error { return e.Cause }

func redactGcloudText(s string, extraSecrets ...string) string {
	s = rePrivateKey.ReplaceAllString(s, "[REDACTED_PRIVATE_KEY]")
	s = reJSONSecret.ReplaceAllString(s, `"$1":"[REDACTED]"`)
	s = reBearerToken.ReplaceAllString(s, "${1}[REDACTED]")
	s = reGoogleAccess.ReplaceAllString(s, "[REDACTED_TOKEN]")
	s = reGoogleRef.ReplaceAllString(s, "[REDACTED_REFRESH_TOKEN]")
	for _, secret := range extraSecrets {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "[REDACTED]")
		}
	}
	return s
}

func isGcloudPermissionErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "permission_denied") ||
		strings.Contains(msg, "permission denied") ||
		strings.Contains(msg, "403") ||
		strings.Contains(msg, "does not have permission") ||
		strings.Contains(msg, "forbidden")
}

func isGcloudNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not_found") ||
		strings.Contains(msg, "not found") ||
		strings.Contains(msg, "404")
}

func isGcloudAuthErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not logged in") ||
		strings.Contains(msg, "reauthentication") ||
		strings.Contains(msg, "active account") ||
		strings.Contains(msg, "gcloud auth login") ||
		strings.Contains(msg, "unauthenticated") ||
		strings.Contains(msg, "401")
}

func runGcloudJSON[T any](ctx context.Context, runner gcloudRunner, configuration string, baseArgs ...string) (T, error) {
	var zero T
	args := append([]string{}, baseArgs...)
	if configuration != "" {
		args = append(args, "--configuration", configuration)
	}
	args = append(args, "--format=json", "--quiet")
	out, err := runner.Run(ctx, args...)
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return zero, &gcpBlockError{
				Code:      "gcloud_not_found",
				Message:   "本机未找到 gcloud 命令，请先安装 Google Cloud CLI 或改用 kiln cloud provider create 显式配置",
				NextSteps: []string{"安装 gcloud CLI 后执行 gcloud auth login，再重试 kiln cloud gcp import --from-gcloud --dry-run --json"},
			}
		}
		if isGcloudAuthErr(err) {
			return zero, &gcpBlockError{
				Code:      "gcloud_auth_required",
				Message:   redactGcloudText(err.Error()),
				NextSteps: []string{"执行 gcloud auth login 完成本机管理员只读查询登录，再重试导入命令"},
				Retryable: true,
			}
		}
		return zero, err
	}
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) == 0 {
		return zero, nil
	}
	var parsed T
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		return zero, fmt.Errorf("解析 gcloud JSON 输出失败：%w", err)
	}
	return parsed, nil
}

type gcpBlockError struct {
	Code       string
	Message    string
	Candidates []string
	NextSteps  []string
	Retryable  bool
}

func (e *gcpBlockError) Error() string { return e.Message }

type gcloudConfigOutput struct {
	Core struct {
		Account string `json:"account"`
		Project string `json:"project"`
	} `json:"core"`
	Compute struct {
		Region string `json:"region"`
		Zone   string `json:"zone"`
	} `json:"compute"`
}

type gcloudProject struct {
	ProjectID      string `json:"projectId"`
	ProjectNumber  string `json:"projectNumber"`
	LifecycleState string `json:"lifecycleState"`
}

type gcloudNetwork struct {
	Name                  string   `json:"name"`
	AutoCreateSubnetworks bool     `json:"autoCreateSubnetworks"`
	SelfLink              string   `json:"selfLink"`
	Subnetworks           []string `json:"subnetworks"`
}

type gcloudSubnetwork struct {
	Name     string `json:"name"`
	Network  string `json:"network"`
	Region   string `json:"region"`
	SelfLink string `json:"selfLink"`
}

type gcloudServiceAccount struct {
	Email       string `json:"email"`
	DisplayName string `json:"displayName"`
	Disabled    bool   `json:"disabled"`
}

type gcloudEnabledService struct {
	Name   string `json:"name"`
	State  string `json:"state"`
	Config struct {
		Name string `json:"name"`
	} `json:"config"`
}

type gcloudWIFPool struct {
	Name  string `json:"name"`
	State string `json:"state"`
}

type gcloudWIFProvider struct {
	Name  string `json:"name"`
	State string `json:"state"`
	OIDC  *struct {
		IssuerURI        string   `json:"issuerUri"`
		AllowedAudiences []string `json:"allowedAudiences"`
	} `json:"oidc"`
}

type gcloudIAMPolicy struct {
	Bindings []struct {
		Role    string   `json:"role"`
		Members []string `json:"members"`
	} `json:"bindings"`
}

func maskEmail(email string) string {
	email = strings.TrimSpace(email)
	local, domain, ok := strings.Cut(email, "@")
	if !ok || local == "" || domain == "" {
		return ""
	}
	if len(local) <= 2 {
		return local[:1] + "***@" + domain
	}
	return local[:2] + "***@" + domain
}

func lastSegment(s string) string {
	s = strings.TrimRight(strings.TrimSpace(s), "/")
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		return s[idx+1:]
	}
	return s
}

func zoneToRegion(zone string) string {
	zone = strings.TrimSpace(zone)
	idx := strings.LastIndex(zone, "-")
	if idx <= 0 || idx >= len(zone)-1 {
		return ""
	}
	return zone[:idx]
}

func stripComputeSelfLink(raw string) string {
	s := strings.TrimSpace(raw)
	if idx := strings.Index(s, "/compute/v1/"); idx >= 0 {
		s = s[idx+len("/compute/v1/"):]
	}
	return strings.Trim(s, "/")
}

func normalizeNetworkRef(raw, defaultProject string) (project, name, canonical string, err error) {
	s := stripComputeSelfLink(raw)
	if s == "" || s == "default" || s == defaultGCPNetworkRef {
		return defaultProject, "default", defaultGCPNetworkRef, nil
	}
	if !strings.Contains(s, "/") {
		return defaultProject, s, "global/networks/" + s, nil
	}
	parts := strings.Split(s, "/")
	switch {
	case len(parts) == 3 && parts[0] == "global" && parts[1] == "networks" && parts[2] != "":
		return defaultProject, parts[2], "global/networks/" + parts[2], nil
	case len(parts) == 5 && parts[0] == "projects" && parts[1] != "" && parts[2] == "global" && parts[3] == "networks" && parts[4] != "":
		canon := "projects/" + parts[1] + "/global/networks/" + parts[4]
		if parts[1] == defaultProject {
			canon = "global/networks/" + parts[4]
		}
		return parts[1], parts[4], canon, nil
	default:
		return "", "", "", fmt.Errorf("无效的 --network 格式 %q，支持网络名称、global/networks/<name> 或 projects/<project>/global/networks/<name>", raw)
	}
}

func normalizeSubnetworkRef(raw, defaultProject string) (project, region, name, canonical string, bare bool, err error) {
	s := stripComputeSelfLink(raw)
	if s == "" {
		return "", "", "", "", false, nil
	}
	if !strings.Contains(s, "/") {
		return defaultProject, "", s, s, true, nil
	}
	parts := strings.Split(s, "/")
	switch {
	case len(parts) == 4 && parts[0] == "regions" && parts[1] != "" && parts[2] == "subnetworks" && parts[3] != "":
		return defaultProject, parts[1], parts[3], "regions/" + parts[1] + "/subnetworks/" + parts[3], false, nil
	case len(parts) == 6 && parts[0] == "projects" && parts[1] != "" && parts[2] == "regions" && parts[3] != "" && parts[4] == "subnetworks" && parts[5] != "":
		canon := "projects/" + parts[1] + "/regions/" + parts[3] + "/subnetworks/" + parts[5]
		if parts[1] == defaultProject {
			canon = "regions/" + parts[3] + "/subnetworks/" + parts[5]
		}
		return parts[1], parts[3], parts[5], canon, false, nil
	default:
		return "", "", "", "", false, fmt.Errorf("无效的 --subnet 格式 %q，支持子网名称、regions/<region>/subnetworks/<name> 或 projects/<project>/regions/<region>/subnetworks/<name>", raw)
	}
}

func isDefaultOrManagedSA(email string) bool {
	lower := strings.ToLower(strings.TrimSpace(email))
	_, domain, ok := strings.Cut(lower, "@")
	if !ok {
		return true
	}
	if strings.HasSuffix(lower, "-compute@developer.gserviceaccount.com") ||
		domain == "appspot.gserviceaccount.com" ||
		domain == "cloudservices.gserviceaccount.com" ||
		domain == "cloudbuild.gserviceaccount.com" ||
		domain == "containerregistry.iam.gserviceaccount.com" ||
		domain == "developer.gserviceaccount.com" {
		return true
	}
	if strings.HasPrefix(domain, "gcp-sa-") ||
		strings.HasSuffix(domain, "-system.iam.gserviceaccount.com") ||
		strings.HasSuffix(domain, "-robot.iam.gserviceaccount.com") {
		return true
	}
	return false
}
