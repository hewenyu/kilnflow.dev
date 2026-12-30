package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"connectrpc.com/connect"
)

// cliError 携带面向自动化与 AI 的结构化错误元数据。
type cliError struct {
	Code        string
	Message     string
	Candidates  []string
	NextSteps   []string
	Retryable   bool
	ExitCode    int
	Details     any
	JSONPayload any
	Cause       error
}

func (e *cliError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return e.Code
}

func (e *cliError) Unwrap() error { return e.Cause }

type jsonErrorEnvelope struct {
	OK         bool     `json:"ok"`
	ErrorCode  string   `json:"error_code"`
	Message    string   `json:"message"`
	Candidates []string `json:"candidates,omitempty"`
	NextSteps  []string `json:"next_steps,omitempty"`
	Retryable  bool     `json:"retryable"`
	Details    any      `json:"details,omitempty"`
}

func (a *app) consumeLeadingJSON(args []string) ([]string, error) {
	i := 0
	for i < len(args) {
		arg := args[i]
		if arg == "--json" || arg == "-json" {
			a.jsonOutput = true
			i++
			continue
		}
		if raw, ok := strings.CutPrefix(arg, "--json="); ok {
			v, perr := strconv.ParseBool(raw)
			if perr != nil {
				return nil, &cliError{
					Code:       "usage_error",
					Message:    fmt.Sprintf("无效的 --json 参数值 %q", raw),
					Candidates: []string{"true", "false"},
					ExitCode:   exitUsage,
				}
			}
			a.jsonOutput = v
			i++
			continue
		}
		if raw, ok := strings.CutPrefix(arg, "-json="); ok {
			v, perr := strconv.ParseBool(raw)
			if perr != nil {
				return nil, &cliError{
					Code:       "usage_error",
					Message:    fmt.Sprintf("无效的 -json 参数值 %q", raw),
					Candidates: []string{"true", "false"},
					ExitCode:   exitUsage,
				}
			}
			a.jsonOutput = v
			i++
			continue
		}
		break
	}
	return args[i:], nil
}

type jsonFlag struct {
	target *bool
}

func (f *jsonFlag) String() string {
	if f == nil || f.target == nil {
		return "false"
	}
	return strconv.FormatBool(*f.target)
}

func (f *jsonFlag) Set(s string) error {
	v, err := strconv.ParseBool(s)
	if err != nil {
		return fmt.Errorf("无效的 --json 参数值 %q", s)
	}
	*f.target = v
	return nil
}

func (f *jsonFlag) IsBoolFlag() bool { return true }

func (a *app) writeJSON(v any) error {
	enc := json.NewEncoder(a.stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func toCLIError(ctx context.Context, err error) *cliError {
	if ctx.Err() != nil {
		return &cliError{
			Code:      "interrupted",
			Message:   "已中断",
			Retryable: true,
			ExitCode:  exitInterrupted,
			Cause:     err,
		}
	}
	if ce, ok := errors.AsType[*cliError](err); ok {
		cp := *ce
		if cp.Code == "" {
			cp.Code = "error"
		}
		if cp.Message == "" {
			cp.Message = cp.Error()
		}
		if cp.ExitCode == 0 {
			switch cp.Code {
			case "usage_error":
				cp.ExitCode = exitUsage
			case "interrupted":
				cp.ExitCode = exitInterrupted
			default:
				cp.ExitCode = exitError
			}
		}
		return &cp
	}
	if ue, ok := errors.AsType[*usageError](err); ok {
		msg := ue.msg
		if msg == "" {
			msg = "命令用法错误"
		}
		return &cliError{
			Code:      "usage_error",
			Message:   msg,
			NextSteps: []string{"运行 kiln --help 查看用法"},
			ExitCode:  exitUsage,
			Cause:     err,
		}
	}
	if connErr, ok := errors.AsType[*connect.Error](err); ok {
		return connectToCLIError(connErr, err)
	}
	return &cliError{
		Code:     "error",
		Message:  err.Error(),
		ExitCode: exitError,
		Cause:    err,
	}
}

func connectToCLIError(ce *connect.Error, outer error) *cliError {
	msg := ce.Message()
	if msg == "" {
		msg = "请求失败"
	}
	if prefix, found := strings.CutSuffix(outer.Error(), ce.Error()); found && prefix != "" {
		msg = prefix + msg
	}
	out := &cliError{
		Code:     ce.Code().String(),
		Message:  msg,
		ExitCode: exitError,
		Cause:    outer,
	}
	switch ce.Code() {
	case connect.CodeUnauthenticated:
		out.NextSteps = []string{"运行 kiln login --server <URL> 重新认证，或检查 KILN_ADMIN_TOKEN"}
	case connect.CodeResourceExhausted, connect.CodeUnavailable, connect.CodeDeadlineExceeded, connect.CodeAborted:
		out.Retryable = true
	}
	return out
}
