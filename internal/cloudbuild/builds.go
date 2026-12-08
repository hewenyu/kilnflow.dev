package cloudbuild

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"
)

// Build 的状态（Build.Status）。
const (
	StatusUnknown       = "STATUS_UNKNOWN"
	StatusPending       = "PENDING"
	StatusQueued        = "QUEUED"
	StatusWorking       = "WORKING"
	StatusSuccess       = "SUCCESS"
	StatusFailure       = "FAILURE"
	StatusInternalError = "INTERNAL_ERROR"
	StatusTimeout       = "TIMEOUT"
	StatusCancelled     = "CANCELLED"
	StatusExpired       = "EXPIRED"
)

// FailureUserBuildStep 是 FailureInfo.Type 中"某个 step 失败"的取值。
const FailureUserBuildStep = "USER_BUILD_STEP"

const (
	listPageSize = 50
	maxListPages = 20
	maxTagLength = 128
)

var tagPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

// Location 是 build 所在的项目和区域。
type Location struct {
	Project string
	Region  string
}

func (l Location) builds() string {
	return "/v1/projects/" + url.PathEscape(l.Project) + "/locations/" + url.PathEscape(l.Region) + "/builds"
}

func (l Location) build(id string) string { return l.builds() + "/" + url.PathEscape(id) }

// Name 返回 build 的资源名 projects/{project}/locations/{region}/builds/{id}。
func (l Location) Name(id string) string {
	return "projects/" + l.Project + "/locations/" + l.Region + "/builds/" + id
}

// Build 是 Cloud Build 的 Build 资源中用到的字段；创建时只填输入字段，输出字段由平台给出。
type Build struct {
	ID             string        `json:"id,omitempty"`
	Name           string        `json:"name,omitempty"`
	Status         string        `json:"status,omitempty"`
	StatusDetail   string        `json:"statusDetail,omitempty"`
	Steps          []Step        `json:"steps,omitempty"`
	Timeout        string        `json:"timeout,omitempty"`
	QueueTTL       string        `json:"queueTtl,omitempty"`
	Tags           []string      `json:"tags,omitempty"`
	Options        *BuildOptions `json:"options,omitempty"`
	ServiceAccount string        `json:"serviceAccount,omitempty"`
	LogsBucket     string        `json:"logsBucket,omitempty"`
	LogURL         string        `json:"logUrl,omitempty"`
	CreateTime     time.Time     `json:"createTime,omitzero"`
	FailureInfo    *FailureInfo  `json:"failureInfo,omitempty"`
}

// Step 是 build 的一个 step。
type Step struct {
	Name     string   `json:"name"`
	Args     []string `json:"args,omitempty"`
	Env      []string `json:"env,omitempty"`
	Status   string   `json:"status,omitempty"`
	ExitCode int      `json:"exitCode,omitempty"`
}

// BuildOptions 是 build 的选项。
type BuildOptions struct {
	MachineType string `json:"machineType,omitempty"`
	Logging     string `json:"logging,omitempty"`
}

// FailureInfo 是 status 为 FAILURE 时平台给出的原因。
type FailureInfo struct {
	Type   string `json:"type"`
	Detail string `json:"detail"`
}

// Duration 把 d 写成 Cloud Build 的 Duration 格式（整秒，向上取整，如 "3600s"）。
func Duration(d time.Duration) string {
	return strconv.FormatInt(int64(math.Ceil(d.Seconds())), 10) + "s"
}

// ValidTag 判断 tag 是否符合 Cloud Build 的规则：字母、数字、下划线、点和连字符，点和连字符不能在开头，最长 128 个字符。
func ValidTag(tag string) bool {
	return len(tag) <= maxTagLength && tagPattern.MatchString(tag)
}

// Create 创建一个 build，返回平台接受的 build（取自返回的 Operation 的 metadata.build）。不重试：返回错误时 build
// 可能已经创建，只有 *APIError（4xx）和 *NotSentError 能确定没有创建，由调用方判断。
func (c *Client) Create(ctx context.Context, loc Location, b *Build) (*Build, error) {
	var op struct {
		Metadata struct {
			Build *Build `json:"build"`
		} `json:"metadata"`
	}
	r := call{method: http.MethodPost, path: loc.builds(), body: b}
	if err := c.do(ctx, r, &op); err != nil {
		return nil, err
	}
	if op.Metadata.Build == nil || op.Metadata.Build.ID == "" {
		return nil, fmt.Errorf("调用 Cloud Build %s %s：响应中没有 build ID", r.method, r.path)
	}
	return op.Metadata.Build, nil
}

// Get 按 ID 取 build；不存在时返回状态码 404 的 *APIError。
func (c *Client) Get(ctx context.Context, loc Location, id string) (*Build, error) {
	if id == "" {
		return nil, errors.New("缺少 build ID")
	}
	var b Build
	if err := c.do(ctx, call{method: http.MethodGet, path: loc.build(id), retry: true}, &b); err != nil {
		return nil, err
	}
	return &b, nil
}

// ListByTag 列出带有 tag 的全部 build（平台按创建时间倒序）。
func (c *Client) ListByTag(ctx context.Context, loc Location, tag string) ([]Build, error) {
	if !ValidTag(tag) {
		return nil, fmt.Errorf("tag %q 不符合 Cloud Build 的规则", tag)
	}
	q := url.Values{"filter": {`tags="` + tag + `"`}, "pageSize": {strconv.Itoa(listPageSize)}}
	var all []Build
	for range maxListPages {
		var page struct {
			Builds        []Build `json:"builds"`
			NextPageToken string  `json:"nextPageToken"`
		}
		if err := c.do(ctx, call{method: http.MethodGet, path: loc.builds(), query: q, retry: true}, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Builds...)
		if page.NextPageToken == "" {
			return all, nil
		}
		q.Set("pageToken", page.NextPageToken)
	}
	return nil, fmt.Errorf("按 tag %q 列出的 build 超过 %d 页", tag, maxListPages)
}

// Cancel 请求取消 build。
func (c *Client) Cancel(ctx context.Context, loc Location, id string) error {
	if id == "" {
		return errors.New("缺少 build ID")
	}
	body := map[string]string{"name": loc.Name(id), "projectId": loc.Project, "id": id}
	return c.do(ctx, call{method: http.MethodPost, path: loc.build(id) + ":cancel", body: body, retry: true}, nil)
}
