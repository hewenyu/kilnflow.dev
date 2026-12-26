package ai

import (
	"fmt"
	"strings"

	"github.com/hewenyu/kilnflow.dev/internal/aireport"
	"github.com/hewenyu/kilnflow.dev/internal/shorten"
)

const (
	maxReviewBodyBytes = 60000
	maxInlineComments  = 50
)

type inlineComment struct {
	Path string
	Line int
	Body string
}

func renderReviewBody(run *Run, rep *aireport.Report) (string, []inlineComment) {
	if rep == nil {
		return "", nil
	}
	var b strings.Builder
	label := "无阻塞问题"
	switch rep.Verdict {
	case aireport.VerdictIssuesFound:
		label = "发现问题"
	case aireport.VerdictIncomplete:
		label = "审计未完成"
	}
	fmt.Fprintf(&b, "## AI 审计：%s\n\n", label)
	if s := strings.TrimSpace(rep.Summary); s != "" {
		fmt.Fprintf(&b, "%s\n\n", s)
	}
	if s := strings.TrimSpace(rep.Scope); s != "" {
		fmt.Fprintf(&b, "**审计范围**：%s\n\n", s)
	}
	var comments []inlineComment
	if len(rep.Findings) > 0 {
		b.WriteString("### 发现的问题\n\n")
		for i, f := range rep.Findings {
			body := formatFinding(f)
			fmt.Fprintf(&b, "%d. %s\n", i+1, body)
			if f.Path != "" && f.Line > 0 && len(comments) < maxInlineComments {
				comments = append(comments, inlineComment{
					Path: f.Path,
					Line: f.Line,
					Body: shorten.Text(body, 8000),
				})
			}
		}
	}
	if len(rep.Checks) > 0 {
		b.WriteString("### 验证摘要\n\n")
		for _, c := range rep.Checks {
			fmt.Fprintf(&b, "- [%s] %s（%s）", c.Result, c.Title, c.Kind)
			if c.Detail != "" {
				fmt.Fprintf(&b, "：%s", c.Detail)
			}
			b.WriteByte('\n')
		}
		b.WriteByte('\n')
	}
	if len(rep.Unverified) > 0 {
		b.WriteString("### 未验证项\n\n")
		for _, u := range rep.Unverified {
			fmt.Fprintf(&b, "- %s\n", u)
		}
		b.WriteByte('\n')
	}
	marker := ""
	if run != nil && run.ID > 0 {
		marker = "\n\n" + reviewMarker(run.ID) + "\n"
	}
	limit := max(0, maxReviewBodyBytes-len(marker)-len(shorten.Ellipsis))
	return shorten.Text(b.String(), limit) + marker, comments
}

func reviewMarker(runID int64) string {
	return fmt.Sprintf("<!-- kiln-ai-review run:%d -->", runID)
}

func formatFinding(f aireport.Finding) string {
	loc := f.Path
	if f.Path != "" && f.Line > 0 {
		loc = fmt.Sprintf("%s:%d", f.Path, f.Line)
	}
	var fb strings.Builder
	fmt.Fprintf(&fb, "**[%s / %s] %s**", f.Severity, f.Evidence, f.Title)
	if loc != "" {
		fmt.Fprintf(&fb, "（`%s`）", loc)
	}
	fb.WriteString("\n\n")
	for _, field := range []struct {
		label, val string
	}{
		{"场景", f.Scenario},
		{"实际", f.Actual},
		{"预期", f.Expected},
		{"影响", f.Impact},
		{"证据", f.Proof},
		{"修复方向", f.Fix},
	} {
		if field.val != "" {
			fmt.Fprintf(&fb, "- %s：%s\n", field.label, field.val)
		}
	}
	if f.Body != "" {
		fmt.Fprintf(&fb, "\n%s\n", f.Body)
	}
	return fb.String()
}
