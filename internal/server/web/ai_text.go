package web

import (
	"github.com/hewenyu/kilnflow.dev/internal/agentcfg"
	"github.com/hewenyu/kilnflow.dev/internal/server/ai"
)

// AI 请求、AI 任务和 AI 开发工作项页面的文字（多语言，见 docs/I18N.md）。

// aiTypeText 返回 AI 请求类型（ai_requests.type）的名称。
func aiTypeText(typ string) uiText {
	if typ == agentcfg.TaskDevelop {
		return message(msgAITypeDevelop)
	}
	return message(msgAITypeReview)
}

// aiRequestTitle 返回 AI 请求的标题，例如"AI 审计请求 #12"。
func aiRequestTitle(typ string, id int64) uiText {
	if typ == agentcfg.TaskDevelop {
		return message(msgAIRequestTitleDev, intArg(argID, id))
	}
	return message(msgAIRequestTitleReview, intArg(argID, id))
}

// aiTaskTitle 返回 AI 任务页的标题，例如"review · AI 审计请求 #12"。
func aiTaskTitle(t *ai.Task) uiText {
	if t.Type == agentcfg.TaskDevelop {
		return message(msgAITaskTitleDev, strArg(argName, t.DisplayName), intArg(argID, t.RequestID))
	}
	return message(msgAITaskTitleReview, strArg(argName, t.DisplayName), intArg(argID, t.RequestID))
}

// aiTypeOptions 返回 AI 请求列表按类型筛选的选项。
func aiTypeOptions() []textOption {
	return []textOption{
		{agentcfg.TaskReview, aiTypeText(agentcfg.TaskReview)},
		{agentcfg.TaskDevelop, aiTypeText(agentcfg.TaskDevelop)},
	}
}

// aiRequestStateOptions 返回 AI 请求列表按状态筛选的选项（与 ai.RequestState 一致）。
func aiRequestStateOptions() []textOption {
	return []textOption{
		{string(ai.RequestQueued), message(msgAIReqStateQueued)},
		{string(ai.RequestActive), message(msgAIReqStateActive)},
		{string(ai.RequestSucceeded), message(msgAIReqStateSucceeded)},
		{string(ai.RequestFailed), message(msgAIReqStateFailed)},
		{string(ai.RequestCancelled), message(msgAIReqStateCancelled)},
		{string(ai.RequestSkipped), message(msgAIReqStateSkipped)},
	}
}

// textOptionValid 表示 v 是选项 opts 中的一个取值。
func textOptionValid(opts []textOption, v string) bool {
	for _, o := range opts {
		if o.Value == v {
			return true
		}
	}
	return false
}
