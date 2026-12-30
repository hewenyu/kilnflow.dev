package gcp

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/httpretry"
)

const opPollMaxMultiplier = 5

var errOperationNotFound = errors.New("gcp zone operation not found")

type zoneOperationResponse struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	TargetLink string `json:"targetLink"`
	SelfLink   string `json:"selfLink"`
	Error      *struct {
		Errors []struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
	} `json:"error"`
}

type computeAPIErrorBody struct {
	Error struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Errors  []struct {
			Message string `json:"message"`
			Domain  string `json:"domain"`
			Reason  string `json:"reason"`
		} `json:"errors"`
	} `json:"error"`
}

func parseZoneOperation(body []byte, action string) (zoneOperationResponse, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return zoneOperationResponse{}, &cloud.CloudError{
			Kind:    cloud.ErrTransient,
			Message: action + "返回空操作响应",
		}
	}
	var op zoneOperationResponse
	if err := json.Unmarshal(body, &op); err != nil {
		return zoneOperationResponse{}, &cloud.CloudError{
			Kind:    cloud.ErrTransient,
			Message: action + "解析操作响应失败",
			Err:     err,
		}
	}
	return op, nil
}

func nextPollDelay(cur, maxDelay time.Duration) time.Duration {
	if cur <= 0 || cur >= maxDelay {
		return maxDelay
	}
	if cur > maxDelay/2 {
		return maxDelay
	}
	return cur * 2
}

func (p *provider) waitZoneOperation(ctx context.Context, zone string, op zoneOperationResponse, action string) (zoneOperationResponse, error) {
	if op.Status == "" || strings.EqualFold(op.Status, "DONE") {
		return op, nil
	}
	opName := strings.TrimSpace(op.Name)
	if opName == "" && op.SelfLink != "" {
		opName = lastPathSegment(op.SelfLink)
	}
	if opName == "" {
		return op, &cloud.CloudError{
			Kind:    cloud.ErrTransient,
			Message: fmt.Sprintf("%s返回未完成操作（status=%s）但缺少操作名", action, op.Status),
		}
	}

	waitCtx, cancel := context.WithTimeout(ctx, p.opWaitTimeout)
	defer cancel()

	opEndpoint := fmt.Sprintf("%s/compute/v1/projects/%s/zones/%s/operations/%s",
		p.apiURL, url.PathEscape(p.cfg.ProjectID), url.PathEscape(zone), url.PathEscape(opName))

	delay := p.opPollInterval
	maxDelay := p.opPollInterval * opPollMaxMultiplier

	for {
		if err := httpretry.Sleep(waitCtx, delay); err != nil {
			return op, &cloud.CloudError{
				Kind:    cloud.ErrTransient,
				Message: fmt.Sprintf("等待%s操作 %s 完成超时或被取消", action, opName),
				Err:     err,
			}
		}
		delay = nextPollDelay(delay, maxDelay)

		next, done, err := p.pollZoneOperationOnce(waitCtx, opEndpoint, opName, action)
		if err != nil {
			if waitCtx.Err() != nil {
				return op, &cloud.CloudError{
					Kind:    cloud.ErrTransient,
					Message: fmt.Sprintf("等待%s操作 %s 完成超时或被取消", action, opName),
					Err:     waitCtx.Err(),
				}
			}
			return op, err
		}
		if done {
			return next, nil
		}
		if next.Status != "" {
			op = next
		}
	}
}

func (p *provider) pollZoneOperationOnce(ctx context.Context, opEndpoint, opName, action string) (zoneOperationResponse, bool, error) {
	status, body, err := p.doJSON(ctx, http.MethodGet, opEndpoint, nil)
	if err != nil {
		if ctx.Err() == nil && cloud.IsKind(err, cloud.ErrTransient) {
			return zoneOperationResponse{}, false, nil
		}
		return zoneOperationResponse{}, false, err
	}
	if status == http.StatusNotFound {
		return zoneOperationResponse{}, false, &cloud.CloudError{
			Kind:    cloud.ErrTransient,
			Message: fmt.Sprintf("查询%s操作 %s 不存在（HTTP 404）", action, opName),
			Err:     errOperationNotFound,
		}
	}
	if httpretry.Retryable(status) {
		return zoneOperationResponse{}, false, nil
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return zoneOperationResponse{}, false, classifyComputeError(status, body, fmt.Sprintf("查询%s操作 %s 失败", action, opName))
	}
	next, err := parseZoneOperation(body, fmt.Sprintf("查询%s操作 %s", action, opName))
	if err != nil {
		return zoneOperationResponse{}, false, err
	}
	if next.Error != nil && len(next.Error.Errors) > 0 {
		return next, true, nil
	}
	if next.Status == "" {
		return zoneOperationResponse{}, false, &cloud.CloudError{
			Kind:    cloud.ErrTransient,
			Message: fmt.Sprintf("查询%s操作 %s 响应缺少 status 字段", action, opName),
		}
	}
	return next, strings.EqualFold(next.Status, "DONE"), nil
}

func (p *provider) waitResourceAbsent(ctx context.Context, endpoint, resourceLabel string) error {
	waitCtx, cancel := context.WithTimeout(ctx, p.opWaitTimeout)
	defer cancel()
	delay := p.opPollInterval
	maxDelay := p.opPollInterval * opPollMaxMultiplier
	for {
		status, body, err := p.doJSON(waitCtx, http.MethodGet, endpoint, nil)
		if err != nil {
			if waitCtx.Err() != nil {
				return &cloud.CloudError{
					Kind:    cloud.ErrTransient,
					Message: fmt.Sprintf("等待%s删除完成超时或被取消", resourceLabel),
					Err:     waitCtx.Err(),
				}
			}
			if !cloud.IsKind(err, cloud.ErrTransient) {
				return err
			}
		} else {
			if status == http.StatusNotFound {
				return nil
			}
			if !httpretry.Retryable(status) && (status < http.StatusOK || status >= http.StatusMultipleChoices) {
				return classifyComputeError(status, body, fmt.Sprintf("确认删除%s失败", resourceLabel))
			}
		}
		if err := httpretry.Sleep(waitCtx, delay); err != nil {
			return &cloud.CloudError{
				Kind:    cloud.ErrTransient,
				Message: fmt.Sprintf("等待%s删除完成超时或被取消", resourceLabel),
				Err:     err,
			}
		}
		delay = nextPollDelay(delay, maxDelay)
	}
}

func classifyZoneOpError(zone string, op zoneOperationResponse, action string) (fallback bool, err error) {
	if op.Error == nil || len(op.Error.Errors) == 0 {
		return false, nil
	}
	first := op.Error.Errors[0]
	code := strings.ToUpper(strings.TrimSpace(first.Code))
	msg := strings.TrimSpace(first.Message)
	detail := cmp.Or(msg, code)

	if isZoneFallbackReason(code, msg) {
		kind := cloud.ErrStockout
		if strings.Contains(code, "QUOTA") || strings.Contains(strings.ToUpper(msg), "QUOTA_EXCEEDED") {
			kind = cloud.ErrQuota
		}
		return true, &cloud.CloudError{
			Kind:    kind,
			Message: fmt.Sprintf("可用区 %s %s失败：%s", zone, action, detail),
		}
	}
	switch {
	case isDiskInUseError([]string{code}, msg):
		return false, &cloud.CloudError{Kind: cloud.ErrDiskInUse, Message: fmt.Sprintf("可用区 %s %s失败（磁盘占用中）：%s", zone, action, detail)}
	case strings.Contains(code, "FORBIDDEN") || strings.Contains(code, "PERMISSION") || strings.Contains(code, "UNAUTHORIZED"):
		return false, &cloud.CloudError{Kind: cloud.ErrAuth, Message: fmt.Sprintf("可用区 %s %s权限不足：%s", zone, action, detail)}
	case code == "RESOURCE_NOT_FOUND" || code == "NOT_FOUND" || strings.HasSuffix(code, "_NOT_FOUND"):
		return false, &cloud.CloudError{Kind: cloud.ErrNotFound, Message: fmt.Sprintf("可用区 %s %s资源不存在：%s", zone, action, detail)}
	case strings.Contains(code, "INVALID") || strings.Contains(code, "BAD_REQUEST") || strings.Contains(code, "CONDITION_NOT_MET"):
		return false, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: fmt.Sprintf("可用区 %s %s配置无效：%s", zone, action, detail)}
	default:
		return false, &cloud.CloudError{Kind: cloud.ErrTransient, Message: fmt.Sprintf("可用区 %s %s操作返回错误：%s", zone, action, detail)}
	}
}

func parseComputeErrorBody(body []byte) (reasons []string, message string) {
	var parsed computeAPIErrorBody
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, strings.TrimSpace(string(body))
	}
	for _, e := range parsed.Error.Errors {
		if e.Reason != "" {
			reasons = append(reasons, e.Reason)
		}
	}
	message = strings.TrimSpace(parsed.Error.Message)
	if message == "" && len(parsed.Error.Errors) > 0 {
		message = strings.TrimSpace(parsed.Error.Errors[0].Message)
	}
	if message == "" {
		message = strings.TrimSpace(string(body))
	}
	return reasons, message
}

func isZoneFallbackReason(reason, message string) bool {
	upperReason := strings.ToUpper(reason)
	upperMsg := strings.ToUpper(message)
	return upperReason == "ZONE_RESOURCE_POOL_EXHAUSTED" ||
		upperReason == "ZONE_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS" ||
		upperReason == "QUOTA_EXCEEDED" ||
		strings.Contains(upperMsg, "ZONE_RESOURCE_POOL_EXHAUSTED") ||
		strings.Contains(upperMsg, "QUOTA_EXCEEDED")
}

func shouldFallbackZone(status int, body []byte) bool {
	if status == http.StatusServiceUnavailable {
		return true
	}
	reasons, msg := parseComputeErrorBody(body)
	if isZoneFallbackReason("", msg) {
		return true
	}
	for _, r := range reasons {
		if isZoneFallbackReason(r, "") {
			return true
		}
	}
	return false
}

func classifyComputeError(status int, body []byte, action string) error {
	reasons, msg := parseComputeErrorBody(body)
	kind := cloud.ErrTransient

	switch {
	case hasReasonOrMessage(reasons, msg, "ZONE_RESOURCE_POOL_EXHAUSTED"):
		kind = cloud.ErrStockout
	case hasReasonOrMessage(reasons, msg, "QUOTA_EXCEEDED"):
		kind = cloud.ErrQuota
	case isDiskInUseError(reasons, msg):
		kind = cloud.ErrDiskInUse
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		kind = cloud.ErrAuth
	case status == http.StatusNotFound || hasReasonOrMessage(reasons, msg, "RESOURCE_NOT_FOUND"):
		kind = cloud.ErrNotFound
	case status == http.StatusBadRequest:
		kind = cloud.ErrInvalidConfig
	case httpretry.Retryable(status):
		kind = cloud.ErrTransient
	}

	return &cloud.CloudError{
		Kind:    kind,
		Message: fmt.Sprintf("%s（HTTP %d）：%s", action, status, msg),
	}
}

func isDiskInUseError(codes []string, msg string) bool {
	upperMsg := strings.ToUpper(msg)
	if strings.Contains(upperMsg, "RESOURCE_IN_USE") ||
		strings.Contains(upperMsg, "DISK_IN_USE") ||
		strings.Contains(upperMsg, "IS ALREADY BEING USED BY") ||
		strings.Contains(upperMsg, "ALREADY IN USE") {
		return true
	}
	for _, c := range codes {
		upper := strings.ToUpper(c)
		if strings.Contains(upper, "RESOURCE_IN_USE") ||
			strings.Contains(upper, "RESOURCEINUSE") ||
			strings.Contains(upper, "DISK_IN_USE") ||
			strings.Contains(upper, "DISKINUSE") {
			return true
		}
	}
	return false
}

func hasReasonOrMessage(reasons []string, msg, needle string) bool {
	if strings.Contains(strings.ToUpper(msg), needle) {
		return true
	}
	for _, r := range reasons {
		if strings.Contains(strings.ToUpper(r), needle) {
			return true
		}
	}
	return false
}
