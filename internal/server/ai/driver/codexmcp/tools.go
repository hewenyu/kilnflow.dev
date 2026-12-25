package codexmcp

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/hewenyu/kilnflow.dev/internal/mcp"
	"github.com/hewenyu/kilnflow.dev/internal/server/ai"
)

func (d *Driver) registerMCP(srv *mcp.Server) {
	srv.RegisterResource(mcp.ResourceDef{
		URI:         HandbookURI,
		Name:        "Kiln Cloud Review Handbook",
		Description: "云端只读审计执行说明。",
		MimeType:    "text/markdown",
		Read: func(context.Context) (string, error) {
			return handbookText(), nil
		},
	})
	srv.RegisterTool(mcp.ToolDef{
		Name:        "acquire_review",
		Title:       "Acquire Review",
		Description: "原子领取下一条待审计任务（或按 idempotency_key 幂等恢复）。",
		InputSchema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"idempotency_key"},
			"properties": map[string]any{
				"idempotency_key": map[string]any{"type": "string", "minLength": 1, "maxLength": 200},
				"repo":            map[string]any{"type": "string", "maxLength": 200},
				"environment_id":  map[string]any{"type": "string", "maxLength": 200},
			},
		},
		Handler: d.handleAcquireReview,
	})
	srv.RegisterTool(mcp.ToolDef{
		Name:        "bind_review_session",
		Title:       "Bind Review Session",
		Description: "绑定云端会话 ID 与链接。",
		InputSchema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"run_id", "epoch", "session_id"},
			"properties": map[string]any{
				"run_id":         map[string]any{"type": "integer", "minimum": 1},
				"epoch":          map[string]any{"type": "integer", "minimum": 1},
				"session_id":     map[string]any{"type": "string", "minLength": 1, "maxLength": 256},
				"session_url":    map[string]any{"type": "string", "maxLength": 1000},
				"environment_id": map[string]any{"type": "string", "maxLength": 200},
			},
		},
		Handler: d.handleBindSession,
	})
	srv.RegisterTool(mcp.ToolDef{
		Name:        "get_review_status",
		Title:       "Get Review Status",
		Description: "查询审计任务当前状态和取消标记。",
		InputSchema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"run_id", "epoch"},
			"properties": map[string]any{
				"run_id": map[string]any{"type": "integer", "minimum": 1},
				"epoch":  map[string]any{"type": "integer", "minimum": 1},
			},
		},
		Handler: d.handleGetStatus,
	})
	srv.RegisterTool(mcp.ToolDef{
		Name:        "submit_review",
		Title:       "Submit Review",
		Description: "提交结构化 aireport v2 审计报告或执行失败原因。",
		InputSchema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"run_id", "epoch", "outcome"},
			"properties": map[string]any{
				"run_id":     map[string]any{"type": "integer", "minimum": 1},
				"epoch":      map[string]any{"type": "integer", "minimum": 1},
				"outcome":    map[string]any{"type": "string", "enum": []any{"report", "failed"}},
				"report":     map[string]any{"type": "object"},
				"reason":     map[string]any{"type": "string", "maxLength": 4000},
				"raw_output": map[string]any{"type": "string", "maxLength": 256000},
			},
		},
		Handler: d.handleSubmitReview,
	})
}

func (d *Driver) handleAcquireReview(ctx context.Context, raw json.RawMessage) (*mcp.ToolResult, error) {
	var in struct {
		IdempotencyKey string `json:"idempotency_key"`
		Repo           string `json:"repo"`
		EnvironmentID  string `json:"environment_id"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, mcp.NewRPCError(mcp.CodeInvalidParams, "invalid arguments", nil)
	}
	res, err := d.ai.AcquireNext(ctx, ai.AcquireRequest{
		Provider:       DriverName,
		RepoFilter:     in.Repo,
		IdempotencyKey: in.IdempotencyKey,
		EnvironmentID:  in.EnvironmentID,
	})
	if err != nil {
		return nil, mapAIError(err)
	}
	if res.Action == "idle" {
		return jsonResult(map[string]any{"action": "idle"})
	}
	return jsonResult(map[string]any{
		"action":             res.Action,
		"run_id":             res.Run.ID,
		"epoch":              res.Run.Epoch,
		"repo":               res.Run.RepoName,
		"pr_number":          res.Run.PRNumber,
		"head_ref":           res.Run.HeadRef,
		"head_sha":           res.Run.HeadSHA,
		"base_ref":           res.Run.BaseRef,
		"base_sha":           res.Run.BaseSHA,
		"model":              res.Run.Model,
		"rules_commit":       res.Run.RulesCommit,
		"task_brief":         res.TaskBrief,
		"bind_deadline":      res.BindDeadline,
		"execution_deadline": res.ExecutionDeadline,
	})
}

func (d *Driver) handleBindSession(ctx context.Context, raw json.RawMessage) (*mcp.ToolResult, error) {
	var in struct {
		RunID         int64  `json:"run_id"`
		Epoch         int64  `json:"epoch"`
		SessionID     string `json:"session_id"`
		SessionURL    string `json:"session_url"`
		EnvironmentID string `json:"environment_id"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, mcp.NewRPCError(mcp.CodeInvalidParams, "invalid arguments", nil)
	}
	att, err := d.ai.BindSession(ctx, ai.BindRequest{
		RunID:         in.RunID,
		Epoch:         in.Epoch,
		SessionID:     in.SessionID,
		SessionURL:    in.SessionURL,
		EnvironmentID: in.EnvironmentID,
	})
	if err != nil {
		return nil, mapAIError(err)
	}
	return jsonResult(map[string]any{
		"run_id":     att.RunID,
		"epoch":      att.Epoch,
		"phase":      att.Phase,
		"session_id": att.SessionID,
	})
}

func (d *Driver) handleGetStatus(ctx context.Context, raw json.RawMessage) (*mcp.ToolResult, error) {
	var in struct {
		RunID int64 `json:"run_id"`
		Epoch int64 `json:"epoch"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, mcp.NewRPCError(mcp.CodeInvalidParams, "invalid arguments", nil)
	}
	st, err := d.ai.GetStatus(ctx, in.RunID, in.Epoch)
	if err != nil {
		return nil, mapAIError(err)
	}
	return jsonResult(map[string]any{
		"run_id":       st.RunID,
		"epoch":        st.Epoch,
		"state":        st.State,
		"phase":        st.Phase,
		"cancelled":    st.Cancelled,
		"state_reason": st.StateReason,
	})
}

func (d *Driver) handleSubmitReview(ctx context.Context, raw json.RawMessage) (*mcp.ToolResult, error) {
	var in struct {
		RunID     int64           `json:"run_id"`
		Epoch     int64           `json:"epoch"`
		Outcome   string          `json:"outcome"`
		Report    json.RawMessage `json:"report"`
		Reason    string          `json:"reason"`
		RawOutput string          `json:"raw_output"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, mcp.NewRPCError(mcp.CodeInvalidParams, "invalid arguments", nil)
	}
	res, err := d.ai.SubmitResult(ctx, ai.SubmitRequest{
		RunID:      in.RunID,
		Epoch:      in.Epoch,
		Outcome:    in.Outcome,
		ReportJSON: in.Report,
		Reason:     in.Reason,
		RawOutput:  in.RawOutput,
	})
	if err != nil {
		return nil, mapAIError(err)
	}
	return jsonResult(map[string]any{
		"run_id":   res.Run.ID,
		"state":    res.Run.State,
		"verdict":  res.Run.Verdict,
		"replayed": res.Replayed,
	})
}

func mapAIError(err error) error {
	switch {
	case errors.Is(err, ai.ErrNotFound):
		return mcp.NewRPCError(mcp.CodeInvalidParams, err.Error(), nil)
	case errors.Is(err, ai.ErrStaleEpoch), errors.Is(err, ai.ErrInvalidStat):
		return mcp.NewRPCError(mcp.CodeConflict, err.Error(), nil)
	case errors.Is(err, ai.ErrInvalidArg):
		return mcp.NewRPCError(mcp.CodeInvalidParams, err.Error(), nil)
	default:
		return err
	}
}

func jsonResult(v any) (*mcp.ToolResult, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return &mcp.ToolResult{
		Content:           []mcp.ContentItem{{Type: "text", Text: string(b)}},
		StructuredContent: v,
	}, nil
}
