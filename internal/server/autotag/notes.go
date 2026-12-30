package autotag

import (
	"fmt"

	"github.com/hewenyu/kilnflow.dev/internal/mergecfg"
	"github.com/hewenyu/kilnflow.dev/internal/shorten"
)

// 记录的原因（Dashboard 多语言，docs/I18N.md 4.3）：领域层不接收语言，给出稳定的原因码和原始参数（Note，写进
// auto_tags.reason_code / reason_params），由 internal/server/web 映射为消息；中文说明（写进 reason）给 CLI、日志和审计日志用，
// 与原因码来自同一个判断。升级前的旧记录没有原因码（Code 为空），Dashboard 原样显示中文说明。

// Note 是一条原因：Code 是原因码（Reason*；为空表示没有，或者是升级前的旧记录），Params 是原始参数。
type Note struct {
	Code   string
	Params NoteParams
}

// NoteParams 是原因的原始参数（JSONB）：只有原因码用到的字段有值。
type NoteParams struct {
	// Tag 是 tag 名；SHA 是占用这个 tag 名的 commit。
	Tag string `json:"tag,omitempty"`
	SHA string `json:"sha,omitempty"`
	// Branch 是 PR 的目标分支；Release 是发版分支（配置的 tag.branch，或者合并那一刻的默认分支）。
	Branch  string `json:"branch,omitempty"`
	Release string `json:"release,omitempty"`
	// Label 是跳过发布的 label。
	Label string `json:"label,omitempty"`
	// Detail 是原样的说明：平台或配置的错误原文。
	Detail string `json:"detail,omitempty"`
}

// auto_tags.reason_code 的取值。
const (
	// ReasonRepoInactive：仓库已停用，放弃还没开始的记录。
	ReasonRepoInactive = "repo_inactive"
	// ReasonRetrying：暂时失败（Detail），稍后重试。
	ReasonRetrying   = "retrying"
	ReasonPlanFailed = "plan_failed"
	ReasonTagFailed  = "tag_failed"
	// ReasonConfigError：默认分支的 .kiln/merge.yml 有错误（Detail）。
	ReasonConfigError = "config_error"
	// ReasonNoTagConfig：默认分支的 .kiln/merge.yml 没有 tag:。
	ReasonNoTagConfig = "no_tag_config"
	// ReasonBranchUnknown：旧记录没有目标分支，无法确认是否合入配置的发版分支（Release）。
	ReasonBranchUnknown = "branch_unknown"
	// ReasonNotTagBranch：目标分支（Branch）不是配置的发版分支 tag.branch（Release）。
	ReasonNotTagBranch = "not_tag_branch"
	// ReasonNotDefaultBranch：省略 tag.branch 时目标分支（Branch）不是合并那一刻的默认分支（Release）。
	ReasonNotDefaultBranch = "not_default_branch"
	// ReasonSkipLabel：PR 有跳过发布的 label（Label）。
	ReasonSkipLabel = "skip_label"
	// ReasonAlreadyTagged：这个 commit 已经有版本 tag。
	ReasonAlreadyTagged = "already_tagged"
	// ReasonVersionOrder：最新的版本 tag（Tag）不在这个 commit 的历史中。
	ReasonVersionOrder = "version_order"
	// ReasonVersionOverflow：下一个版本（Tag）超出范围。
	ReasonVersionOverflow = "version_overflow"
	// ReasonTagOccupied：tag 名（Tag）已经指向别的 commit（SHA），重新计算。
	ReasonTagOccupied = "tag_occupied"
	// ReasonTagRejected：平台拒绝创建 tag（Tag，Detail）。
	ReasonTagRejected = "tag_rejected"
	// ReasonPermission：平台拒绝（Detail），GitHub App 需要 Contents 的读写权限。
	ReasonPermission = "permission"
)

// ReasonCodes 返回全部原因码（契约测试用：Dashboard 为每一个给出消息）。
func ReasonCodes() []string {
	return []string{
		ReasonRepoInactive, ReasonRetrying, ReasonPlanFailed, ReasonTagFailed, ReasonConfigError, ReasonNoTagConfig, ReasonBranchUnknown, ReasonNotTagBranch,
		ReasonNotDefaultBranch, ReasonSkipLabel, ReasonAlreadyTagged, ReasonVersionOrder, ReasonVersionOverflow,
		ReasonTagOccupied, ReasonTagRejected, ReasonPermission,
	}
}

// note 返回原因码 code（参数 p）。原样的说明（Detail）按保存的上限截断。
func note(code string, p NoteParams) Note {
	p.Detail = shorten.Text(p.Detail, maxReasonLen)
	return Note{Code: code, Params: p}
}

// Text 返回中文说明（写进 reason）。没有原因码时为空。
func (n Note) Text() string {
	p := n.Params
	switch n.Code {
	case ReasonRepoInactive:
		return "仓库已停用（GitHub App 不再能访问这个仓库）"
	case ReasonRetrying:
		return "暂时失败，稍后重试：" + p.Detail
	case ReasonPlanFailed:
		return "发布规划连续失败，已停止自动重试。" + p.Detail
	case ReasonTagFailed:
		return "创建 tag 连续失败，已停止自动重试。" + p.Detail
	case ReasonConfigError:
		return "默认分支的配置错误：" + p.Detail
	case ReasonNoTagConfig:
		return "默认分支的 " + mergecfg.Path + " 没有 tag:"
	case ReasonBranchUnknown:
		return "历史记录未记下目标分支，无法确认是否合入发版分支 " + p.Release
	case ReasonNotTagBranch:
		return fmt.Sprintf("目标分支 %s 不是配置的发版分支 %s，不自动打 tag", p.Branch, p.Release)
	case ReasonNotDefaultBranch:
		return fmt.Sprintf("目标分支 %s 不是发版分支 %s，不自动打 tag", p.Branch, p.Release)
	case ReasonSkipLabel:
		return "PR 有 " + p.Label
	case ReasonAlreadyTagged:
		return "这个 commit 已经有版本 tag"
	case ReasonVersionOrder:
		return fmt.Sprintf("最新的版本 tag %s 不在这个 commit 的历史中（已有更新的提交打了 tag，或者有人在其他分支打了更大的版本）", p.Tag)
	case ReasonVersionOverflow:
		return fmt.Sprintf("下一个版本 %s 超出范围（X.Y.Z 的每个数字最多 9 位）", p.Tag)
	case ReasonTagOccupied:
		return fmt.Sprintf("tag %s 已经指向 %s，重新计算", p.Tag, shorten.Hash(p.SHA))
	case ReasonTagRejected:
		return fmt.Sprintf("创建 tag %s 被拒绝：%s", p.Tag, p.Detail)
	case ReasonPermission:
		return p.Detail + "（GitHub App 需要 Contents 的读写权限）"
	}
	return ""
}
