package gcpcloudbuild

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
)

// 池配置中 logging 的取值（Cloud Build 的 BuildOptions.logging）。
const (
	LoggingLegacy       = "LEGACY"
	LoggingGCSOnly      = "GCS_ONLY"
	LoggingCloudLogging = "CLOUD_LOGGING_ONLY"
	LoggingNone         = "NONE"
)

var (
	// machineTypes 是 Cloud Build 文档列出的、没有废弃的默认池机型。
	machineTypes   = []string{"E2_MEDIUM", "E2_STANDARD_2", "E2_HIGHCPU_8", "E2_HIGHCPU_32"}
	loggingModes   = []string{LoggingLegacy, LoggingGCSOnly, LoggingCloudLogging, LoggingNone}
	projectPattern = regexp.MustCompile(`^([a-z0-9.-]+:)?[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
	regionPattern  = regexp.MustCompile(`^(global|[a-z]+(-[a-z0-9]+)+)$`)
	imagePattern   = regexp.MustCompile(`^[^\s@]+@sha256:[0-9a-f]{64}$`)
	saPattern      = regexp.MustCompile(`^projects/[^/\s]+/serviceAccounts/[^/\s]+$`)
	bucketPattern  = regexp.MustCompile(`^gs://[a-z0-9][a-z0-9._-]{1,221}[a-z0-9](/\S*)?$`)
)

// Config 是 gcp-cloudbuild 池的配置（JSON）。
type Config struct {
	Project string `json:"project"`
	Region  string `json:"region"`
	// RunnerImage 是 kiln-runner 的镜像，必须用 @sha256: digest 固定。
	RunnerImage string `json:"runner_image"`
	MachineType string `json:"machine_type,omitempty"`
	// ServiceAccount 形如 projects/{project}/serviceAccounts/{email 或 uniqueId}；为空时用项目默认的构建服务账号。
	ServiceAccount string `json:"service_account,omitempty"`
	Logging        string `json:"logging,omitempty"`
	// LogsBucket 形如 gs://bucket[/path]。
	LogsBucket string `json:"logs_bucket,omitempty"`
}

// ParseConfig 解析并校验池配置；按精确字段名匹配，拒绝未知字段、大小写变体与重复字段。
func ParseConfig(raw json.RawMessage) (Config, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return Config{}, fmt.Errorf("池配置无效：%w", err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return Config{}, errors.New("池配置无效：必须是 JSON 对象")
	}
	var c Config
	seen := map[string]bool{}
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return Config{}, fmt.Errorf("池配置无效：%w", err)
		}
		key, ok := kt.(string)
		if !ok {
			return Config{}, errors.New("池配置无效：对象键必须是字符串")
		}
		if seen[key] {
			return Config{}, fmt.Errorf("池配置无效：字段 %q 重复", key)
		}
		seen[key] = true
		dst := c.fieldPtr(key)
		if dst == nil {
			return Config{}, fmt.Errorf("池配置无效：不认识的字段 %q", key)
		}
		var val any
		if err := dec.Decode(&val); err != nil {
			return Config{}, fmt.Errorf("池配置无效：字段 %q：%w", key, err)
		}
		if val == nil {
			continue
		}
		s, ok := val.(string)
		if !ok {
			return Config{}, fmt.Errorf("池配置无效：字段 %q 必须是字符串", key)
		}
		*dst = s
	}
	if _, err := dec.Token(); err != nil {
		return Config{}, fmt.Errorf("池配置无效：%w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Config{}, errors.New("池配置无效：JSON 之后还有多余的内容")
	}
	if err := c.validate(); err != nil {
		return Config{}, fmt.Errorf("池配置无效：%w", err)
	}
	return c, nil
}

func (c *Config) fieldPtr(key string) *string {
	switch key {
	case "project":
		return &c.Project
	case "region":
		return &c.Region
	case "runner_image":
		return &c.RunnerImage
	case "machine_type":
		return &c.MachineType
	case "service_account":
		return &c.ServiceAccount
	case "logging":
		return &c.Logging
	case "logs_bucket":
		return &c.LogsBucket
	}
	return nil
}

func (c *Config) validate() error {
	switch {
	case c.Project == "":
		return errors.New("缺少 project")
	case !projectPattern.MatchString(c.Project):
		return fmt.Errorf("project %q 不是有效的项目 ID", c.Project)
	case c.Region == "":
		return errors.New("缺少 region")
	case !regionPattern.MatchString(c.Region):
		return fmt.Errorf("region %q 不是有效的区域", c.Region)
	case c.RunnerImage == "":
		return errors.New("缺少 runner_image")
	case !imagePattern.MatchString(c.RunnerImage):
		return fmt.Errorf("runner_image %q 必须用 @sha256:<64 位十六进制> 固定 digest", c.RunnerImage)
	case c.MachineType != "" && !slices.Contains(machineTypes, c.MachineType):
		return fmt.Errorf("machine_type %q 无效，可选 %s", c.MachineType, strings.Join(machineTypes, "、"))
	case c.ServiceAccount != "" && !saPattern.MatchString(c.ServiceAccount):
		return fmt.Errorf("service_account %q 必须形如 projects/<项目>/serviceAccounts/<邮箱>", c.ServiceAccount)
	case c.Logging != "" && !slices.Contains(loggingModes, c.Logging):
		return fmt.Errorf("logging %q 无效，可选 %s", c.Logging, strings.Join(loggingModes, "、"))
	case c.LogsBucket != "" && !bucketPattern.MatchString(c.LogsBucket):
		return fmt.Errorf("logs_bucket %q 必须形如 gs://<bucket>", c.LogsBucket)
	case c.Logging == LoggingCloudLogging || c.Logging == LoggingNone:
		if c.LogsBucket != "" {
			return fmt.Errorf("logging 为 %s 时不能设置 logs_bucket", c.Logging)
		}
	case c.ServiceAccount != "" && c.LogsBucket == "":
		return fmt.Errorf("指定 service_account 时必须设置 logs_bucket，或把 logging 设为 %s 或 %s", LoggingCloudLogging, LoggingNone)
	}
	return nil
}
