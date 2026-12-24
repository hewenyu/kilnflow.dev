// Package managed 把预留到托管池的 CI job 交给外部平台执行（docs/spec/11-ci-managed.md）：池的配置、提交、对账和
// attempt token。平台只负责起一个一次性 Runner（kiln-runner attempt），执行语义与 Native Runner 相同。
package managed

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
)

// Submission 是交给 Provider 的一次执行。
type Submission struct {
	// Tag 在平台上唯一标识这次执行（TagFor）。Provider 把它写到平台的执行上，Observe 在没有 ExternalID 时按它查找。
	Tag string
	// ServerURL、Token 是一次性 Runner 连接 Server 的地址和 attempt token。
	ServerURL string
	Token     string
	// Timeout 是执行的时限，由平台强制。
	Timeout time.Duration
}

// Submitted 是平台接受的一次执行。
type Submitted struct {
	// ExternalID 是平台上这次执行的标识。
	ExternalID string
	// URL 是平台控制台中这次执行的页面；没有时为空。
	URL string
}

// State 是平台上一次执行的状态。
type State string

const (
	// StateAbsent 是平台上没有这次执行。
	StateAbsent State = "absent"
	// StateQueued 是平台已接受，还没有开始。
	StateQueued State = "queued"
	// StateRunning 是正在执行。
	StateRunning State = "running"
	// StateEnded 是已经结束，不会再有变化。
	StateEnded State = "ended"
)

// End 是平台上一次执行结束的方式。
type End string

const (
	// EndExited 是一次性 Runner 自己退出（不论退出码）。
	EndExited End = "exited"
	// EndTimedOut 是超过 Submission.Timeout，被平台结束。
	EndTimedOut End = "timed_out"
	// EndCancelled 是被取消。
	EndCancelled End = "cancelled"
	// EndExpired 是在平台上排队太久被丢弃，没有执行过。
	EndExpired End = "expired"
	// EndFailed 是平台自己的故障。
	EndFailed End = "failed"
)

// Observation 是 Provider 对一次执行的观察。
type Observation struct {
	State State
	// ExternalID、URL 在 State 不是 StateAbsent 时与 Submitted 的相同。
	ExternalID string
	URL        string
	// End 在 State 是 StateEnded 时有值。
	End End
	// Detail 是平台给出的状态说明，写进 job 的原因。
	Detail string
}

// RejectedError 表示平台明确没有创建执行（配置、权限、配额）。Submit 返回的其他错误都按结果不明处理。
type RejectedError struct{ Err error }

func (e *RejectedError) Error() string { return e.Err.Error() }
func (e *RejectedError) Unwrap() error { return e.Err }

// Provider 在一个外部平台上执行一次性 Runner。实现不保存状态，可以并发调用。
type Provider interface {
	// Platforms 返回这个平台支持的 linux 平台；返回空切片表示接受全部 linux 平台。
	Platforms() []string
	// Account 返回凭据对应的平台账号身份（例如服务账号邮箱）；非空时，池有在途执行仍允许在 Provider 和配置
	// 不变的前提下轮换同一账号的新凭据，恢复旧凭据失效后的对账能力；返回空串时在途期间禁止更换凭据。
	Account() string
	// MaxTimeout 返回平台允许的单次执行最长时限（包含余量）；0 表示不限。
	MaxTimeout() time.Duration
	// Submit 提交一次执行。调用方保证同一个 Tag 至多调用一次。
	Submit(ctx context.Context, s Submission) (Submitted, error)
	// Observe 查一次执行：externalID 非空时按它查，否则按 tag 查。
	Observe(ctx context.Context, tag, externalID string) (Observation, error)
	// Cancel 请求结束一次执行；已经结束或不存在时返回 nil。
	Cancel(ctx context.Context, externalID string) error
}

// Factory 用池的配置和凭据构造 Provider，配置或凭据无效时返回错误。
type Factory func(config json.RawMessage, credential []byte) (Provider, error)

// TagFor 返回兼容旧记录的确定性标记：小写字母、数字和连字符。新提交使用带随机后缀的 NewSubmitTag。
func TagFor(attemptID, epoch int64) string {
	return fmt.Sprintf("kiln-a%d-e%d", attemptID, epoch)
}

// NewSubmitTag 生成单次提交独有的平台标记，避免同一外部项目先后接入多个 Kiln 数据库时与历史构建撞名。
func NewSubmitTag(attemptID, epoch int64) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("kiln-a%d-e%d-%s", attemptID, epoch, hex.EncodeToString(b[:]))
}
