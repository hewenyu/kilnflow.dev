package web

import (
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/agentcfg"
	"github.com/hewenyu/kilnflow.dev/internal/server/ai"
)

// TestAITitles：页面标题按请求类型给出消息，任务名（原样的内容）作为参数。
func TestAITitles(t *testing.T) {
	if got := textZH(t, aiRequestTitle(agentcfg.TaskReview, 12)); got != "AI 审计请求 #12" {
		t.Errorf("审计请求的标题 = %q", got)
	}
	if got := textZH(t, aiRequestTitle(agentcfg.TaskDevelop, 13)); got != "AI 开发请求 #13" {
		t.Errorf("开发请求的标题 = %q", got)
	}
	task := &ai.Task{Type: agentcfg.TaskDevelop, DisplayName: "claude · 选题", RequestID: 13}
	if got := textZH(t, aiTaskTitle(task)); got != "claude · 选题 · AI 开发请求 #13" {
		t.Errorf("任务的标题 = %q", got)
	}
}
