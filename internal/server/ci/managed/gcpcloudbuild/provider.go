// Package gcpcloudbuild 是 Google Cloud Build 上的托管执行（managed.Provider）：一次执行是一个 build、一个 step，
// step 是 runner_image 中的一次性 kiln-runner（kiln-runner attempt）。
package gcpcloudbuild

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloudbuild"
	"github.com/hewenyu/kilnflow.dev/internal/httpretry"
	"github.com/hewenyu/kilnflow.dev/internal/redact"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/managed"
)

const (
	// Name 是这个 Provider 在托管池配置中的名称。
	Name = "gcp-cloudbuild"
	// Tag 是每个由 Kiln 提交的 build 都带的标记。
	Tag = "kiln"
	// QueueTTL 是 build 在平台上排队的上限，超过后平台把它结束为 EXPIRED。
	QueueTTL = time.Hour
	// MaxBuildTimeout 是 Cloud Build 允许的单个 build 最长超时（24 小时 / 86400 秒）。
	MaxBuildTimeout = 24 * time.Hour
	// RunnerDir 是一次性 Runner 的数据目录（在 build 的 /workspace 中）。
	RunnerDir = "/workspace/.kiln"

	runnerCommand = "attempt"
	envServer     = "KILN_SERVER"
	envToken      = "KILN_ATTEMPT_TOKEN"
	envRunnerDir  = "KILN_RUNNER_DIR"
)

// rejectedStatuses 是创建 build 时能确定平台没有创建的状态码：参数或配置（400）、认证（401）、权限（403）、
// 项目或区域不存在（404）、配额（429）。
var (
	rejectedStatuses = []int{
		http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusTooManyRequests,
	}
	supportedPlatforms = []string{"linux/amd64"}
)

// Provider 在一个 Cloud Build 项目和区域中执行一次性 Runner。
type Provider struct {
	cfg     Config
	loc     cloudbuild.Location
	account string
	client  *cloudbuild.Client
}

var (
	_ managed.Provider = (*Provider)(nil)
	_ managed.Factory  = New
)

// New 用池配置和服务账号的 JSON key 构造 Provider（managed.Factory）。
func New(config json.RawMessage, credential []byte) (managed.Provider, error) {
	return NewWithOptions(config, credential, cloudbuild.Options{})
}

// NewWithOptions 与 New 相同，opts 可以替换 API 端点、token 端点和 HTTP 客户端（测试用）。
func NewWithOptions(config json.RawMessage, credential []byte, opts cloudbuild.Options) (*Provider, error) {
	cfg, err := ParseConfig(config)
	if err != nil {
		return nil, err
	}
	key, err := cloudbuild.ParseKey(credential)
	if err != nil {
		return nil, err
	}
	client, err := cloudbuild.New(key, opts)
	if err != nil {
		return nil, err
	}
	return &Provider{cfg: cfg, loc: cloudbuild.Location{Project: cfg.Project, Region: cfg.Region}, account: key.Email, client: client}, nil
}

// Platforms 返回 Cloud Build 支持的平台。
func (*Provider) Platforms() []string { return slices.Clone(supportedPlatforms) }

// Account 返回服务账号邮箱，用于在途执行期间校验同一账号的凭据轮换。
func (p *Provider) Account() string { return p.account }

// MaxTimeout 返回 Cloud Build 允许的单次 build 最长时限（24 小时）。
func (*Provider) MaxTimeout() time.Duration { return MaxBuildTimeout }

// Submit 创建一个 build。只有平台明确没有创建时返回 *managed.RejectedError；不重试。
func (p *Provider) Submit(ctx context.Context, s managed.Submission) (managed.Submitted, error) {
	b, err := p.build(s)
	if err != nil {
		return managed.Submitted{}, &managed.RejectedError{Err: err}
	}
	created, err := p.client.Create(ctx, p.loc, b)
	if err != nil {
		rejected := notCreated(err)
		err = httpretry.Transport(fmt.Errorf("提交 Cloud Build：%w", err), func(m string) string { return redact.String(m, s.Token) })
		if rejected {
			return managed.Submitted{}, &managed.RejectedError{Err: err}
		}
		return managed.Submitted{}, err
	}
	return managed.Submitted{ExternalID: created.ID, URL: created.LogURL}, nil
}

func (p *Provider) build(s managed.Submission) (*cloudbuild.Build, error) {
	switch {
	case !cloudbuild.ValidTag(s.Tag):
		return nil, fmt.Errorf("标记 %q 不符合 Cloud Build 的 tag 规则", s.Tag)
	case s.Tag == Tag:
		return nil, fmt.Errorf("标记不能是保留的 %q", Tag)
	case s.ServerURL == "":
		return nil, errors.New("缺少 Server 地址")
	case s.Token == "":
		return nil, errors.New("缺少 attempt token")
	case s.Timeout <= 0:
		return nil, errors.New("缺少执行时限")
	case s.Timeout > MaxBuildTimeout:
		return nil, fmt.Errorf("执行时限 %s 超过 Cloud Build 上限 %s", s.Timeout, MaxBuildTimeout)
	}
	b := &cloudbuild.Build{
		Steps: []cloudbuild.Step{{
			Name: p.cfg.RunnerImage,
			Args: []string{runnerCommand},
			Env:  []string{envServer + "=" + s.ServerURL, envToken + "=" + s.Token, envRunnerDir + "=" + RunnerDir},
		}},
		Timeout:        cloudbuild.Duration(s.Timeout),
		QueueTTL:       cloudbuild.Duration(QueueTTL),
		Tags:           []string{Tag, s.Tag},
		ServiceAccount: p.cfg.ServiceAccount,
		LogsBucket:     p.cfg.LogsBucket,
	}
	if p.cfg.MachineType != "" || p.cfg.Logging != "" {
		b.Options = &cloudbuild.BuildOptions{MachineType: p.cfg.MachineType, Logging: p.cfg.Logging}
	}
	return b, nil
}

func notCreated(err error) bool {
	if _, ok := errors.AsType[*cloudbuild.NotSentError](err); ok {
		return true
	}
	ae, ok := errors.AsType[*cloudbuild.APIError](err)
	return ok && slices.Contains(rejectedStatuses, ae.Status)
}

// Observe 查一次执行：有 externalID 时按 ID 取，否则按标记列出。
func (p *Provider) Observe(ctx context.Context, tag, externalID string) (managed.Observation, error) {
	if externalID != "" {
		b, err := p.client.Get(ctx, p.loc, externalID)
		if cloudbuild.IsStatus(err, http.StatusNotFound) {
			return managed.Observation{State: managed.StateAbsent}, nil
		}
		if err != nil {
			return managed.Observation{}, fmt.Errorf("查询 Cloud Build %s：%w", externalID, err)
		}
		return observe(b, "")
	}
	builds, err := p.client.ListByTag(ctx, p.loc, tag)
	if err != nil {
		return managed.Observation{}, fmt.Errorf("按标记 %s 查询 Cloud Build：%w", tag, err)
	}
	if len(builds) == 0 {
		return managed.Observation{State: managed.StateAbsent}, nil
	}
	if len(builds) > 1 {
		ids := make([]string, len(builds))
		for i, b := range builds {
			ids[i] = b.ID
		}
		return managed.Observation{}, fmt.Errorf("按标记 %s 查到 %d 个 Cloud Build（%s），无法确定哪一个是当前执行", tag, len(builds), strings.Join(ids, "、"))
	}
	return observe(&builds[0], "")
}

func observe(b *cloudbuild.Build, note string) (managed.Observation, error) {
	o := managed.Observation{ExternalID: b.ID, URL: b.LogURL}
	switch b.Status {
	case cloudbuild.StatusPending, cloudbuild.StatusQueued:
		o.State = managed.StateQueued
	case cloudbuild.StatusWorking:
		o.State = managed.StateRunning
	case cloudbuild.StatusSuccess:
		o.State, o.End = managed.StateEnded, managed.EndExited
	case cloudbuild.StatusFailure:
		o.State, o.End = managed.StateEnded, failureEnd(b)
	case cloudbuild.StatusTimeout:
		o.State, o.End = managed.StateEnded, managed.EndTimedOut
	case cloudbuild.StatusCancelled:
		o.State, o.End = managed.StateEnded, managed.EndCancelled
	case cloudbuild.StatusExpired:
		o.State, o.End = managed.StateEnded, managed.EndExpired
	case cloudbuild.StatusInternalError:
		o.State, o.End = managed.StateEnded, managed.EndFailed
	default:
		return managed.Observation{}, fmt.Errorf("build %s 的状态 %q 无法识别", b.ID, b.Status)
	}
	o.Detail = detail(b, note)
	return o, nil
}

// failureEnd 区分 step 自己退出（失败原因是 USER_BUILD_STEP，且 step 有非零退出码）和平台没能运行 step（拉不到镜像等）。
func failureEnd(b *cloudbuild.Build) managed.End {
	if b.FailureInfo == nil || b.FailureInfo.Type != cloudbuild.FailureUserBuildStep {
		return managed.EndFailed
	}
	if len(b.Steps) == 0 || b.Steps[0].ExitCode == 0 {
		return managed.EndFailed
	}
	return managed.EndExited
}

func detail(b *cloudbuild.Build, note string) string {
	parts := []string{"Cloud Build " + b.Status}
	if f := b.FailureInfo; f != nil {
		parts = append(parts, strings.TrimSpace(f.Type+" "+f.Detail))
	}
	if len(b.Steps) > 0 && b.Steps[0].ExitCode != 0 {
		parts = append(parts, fmt.Sprintf("退出码 %d", b.Steps[0].ExitCode))
	}
	if b.StatusDetail != "" {
		parts = append(parts, b.StatusDetail)
	}
	if note != "" {
		parts = append(parts, note)
	}
	return strings.Join(parts, "；")
}

// Cancel 请求取消 build；build 已经结束或不存在时返回 nil。
func (p *Provider) Cancel(ctx context.Context, externalID string) error {
	err := p.client.Cancel(ctx, p.loc, externalID)
	if err == nil {
		return nil
	}
	ae, ok := errors.AsType[*cloudbuild.APIError](err)
	if !ok || ae.Status >= http.StatusInternalServerError {
		return fmt.Errorf("取消 Cloud Build %s：%w", externalID, err)
	}
	o, oerr := p.Observe(ctx, "", externalID)
	if oerr == nil && (o.State == managed.StateEnded || o.State == managed.StateAbsent) {
		return nil
	}
	return fmt.Errorf("取消 Cloud Build %s：%w", externalID, err)
}
