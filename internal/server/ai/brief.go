package ai

import (
	"fmt"
	"strings"
)

func renderTaskBrief(r *Run) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Kiln AI 审计任务 #%d（epoch %d）\n\n", r.ID, r.Epoch)
	fmt.Fprintf(&b, "- 仓库：%s\n", r.RepoName)
	if r.PRNumber > 0 {
		fmt.Fprintf(&b, "- PR：#%d\n", r.PRNumber)
		fmt.Fprintf(&b, "- 从目标仓库按提交 %s 取源码，核对 HEAD 与该 SHA 一致再审计。\n", r.HeadSHA)
	}
	if r.BaseRef != "" {
		fmt.Fprintf(&b, "- 目标分支：%s（%s）\n", r.BaseRef, r.BaseSHA)
	}
	if r.HeadRef != "" {
		fmt.Fprintf(&b, "- 待审分支：%s（%s）\n", r.HeadRef, r.HeadSHA)
	} else {
		fmt.Fprintf(&b, "- 待审提交：%s\n", r.HeadSHA)
	}
	fmt.Fprintf(&b, "- 驱动：%s\n", r.Provider)
	if r.Model != "" {
		fmt.Fprintf(&b, "- 模型：%s\n", r.Model)
	}
	if r.RulesCommit != "" {
		fmt.Fprintf(&b, "- 权威规则来源：%s（%s）\n", r.RulesCommit, r.RulesDigest)
	}
	if len(r.AllowedRepos) > 0 {
		fmt.Fprintf(&b, "- 允许访问仓库：%s\n", strings.Join(r.AllowedRepos, ", "))
	}
	b.WriteString("\n## 执行步骤\n\n")
	b.WriteString("1. 启动云端审计会话后调用 `bind_review_session` 绑定 `session_id`。\n")
	b.WriteString("2. 在只读上下文内对照目标分支规则审计待审提交。\n")
	b.WriteString("3. 按 `aireport` v2 Schema 调用 `submit_review` 提交结果（不含 `version` 字段；空数组写成 `[]`）。\n")
	if strings.TrimSpace(r.Instructions) != "" {
		b.WriteString("\n## 审计说明（来自目标分支）\n\n")
		b.WriteString(strings.TrimSpace(r.Instructions))
		b.WriteByte('\n')
	}
	return b.String()
}
