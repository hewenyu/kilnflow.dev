package repodir

import (
	"context"
	"errors"
	"fmt"
	"strings"

	gh "github.com/hewenyu/kilnflow.dev/internal/github"
	"github.com/hewenyu/kilnflow.dev/internal/gitref"
	"github.com/hewenyu/kilnflow.dev/internal/server/gitread"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

// PullDenied 表示已确定本次不能规划，区别于需要重试的 GitHub 错误。
type PullDenied string

func (d PullDenied) Error() string { return string(d) }

const PermissionLookupFailed = "查询 PR 作者在目标仓库的写权限失败"

func CheckPull(ctx context.Context, inst *gh.Inst, repo *store.Repo, pr *gh.PullRequest) error {
	if pr.Head.Repo.ID <= 0 || pr.Base.Repo.ID <= 0 || pr.Base.Repo.ID != repo.ID {
		return PullDenied("PR 来源仓库缺失或目标仓库不符")
	}
	if !gh.IsFork(pr.Head, pr.Base) {
		return nil
	}
	if pr.Number <= 0 || pr.State != "open" || pr.Head.Ref == "" || pr.Base.Ref == "" ||
		!gitread.IsFullSHA(pr.Head.SHA) || pr.Head.SHA == gitref.ZeroSHA ||
		!gitread.IsFullSHA(pr.Base.SHA) || pr.Base.SHA == gitref.ZeroSHA {
		return PullDenied("fork PR 未打开或缺少有效的 head、base 信息")
	}
	author := pr.User
	if author.ID <= 0 || author.Login == "" || author.Type != "User" || pr.Head.Repo.Owner.ID != author.ID {
		return PullDenied("无法确认 fork 属于 PR 作者本人")
	}
	permission, err := inst.GetCollaboratorPermission(ctx, repo.FullName(), author.Login)
	if gh.IsNotFound(err) {
		return PullDenied("未查到 PR 作者在目标仓库的写权限")
	}
	if err != nil {
		return fmt.Errorf("%s：%w", PermissionLookupFailed, err)
	}
	switch permission.Permission {
	case "write", "maintain", "admin":
		if permission.User.ID != author.ID || !strings.EqualFold(permission.User.Login, author.Login) {
			return PullDenied("GitHub 权限查询返回的账号与 PR 作者不符")
		}
		return nil
	default:
		return PullDenied("PR 作者没有目标仓库写权限")
	}
}

func PullForChecks(ctx context.Context, client *gh.Client, repo *store.Repo, number int) (*gh.PullRequest, error) {
	if client == nil {
		return nil, errors.New("未配置 GitHub App")
	}
	if !repo.Active {
		return nil, PullDenied("目标仓库已停用")
	}
	inst := client.Inst(repo.InstallationID)
	pr, err := inst.GetPull(ctx, repo.FullName(), number)
	if err != nil {
		return nil, fmt.Errorf("读取 PR #%d：%w", number, err)
	}
	if pr.Number != number {
		return nil, PullDenied("返回的 PR 编号不符")
	}
	if err := CheckPull(ctx, inst, repo, &pr.PullRequest); err != nil {
		return nil, err
	}
	return &pr.PullRequest, nil
}
