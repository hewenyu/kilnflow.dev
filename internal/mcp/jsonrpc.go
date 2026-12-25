// Package mcp 实现无外部依赖的 MCP Streamable HTTP / 2.0 JSON-RPC 服务端分发、
// 严格 Schema 校验、Standard Webhooks 签名验签与防 SSRF 回调投递。
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	ProtocolVersion2025    = "2025-03-26"
	ProtocolVersion202506  = "2025-06-18"
	ProtocolVersion202511  = "2025-11-25"
	ProtocolVersion2024    = "2024-11-05"
	ProtocolVersion2026    = "2026-07-28"
	MaxRPCBodyBytes        = 256 << 10
	CodeParseError         = -32700
	CodeInvalidRequest     = -32600
	CodeMethodNotFound     = -32601
	CodeInvalidParams      = -32602
	CodeInternalError      = -32603
	CodeCallbackError      = -32015
	CodeUnauthorized       = -32001
	CodeForbidden          = -32003
	CodeConflict           = -32009
	ReasonChallengeFailed  = "challenge_failed"
	ReasonCallbackTimeout  = "timeout"
	ReasonCallbackRejected = "callback_rejected"
	ReasonCallbackInvalid  = "invalid_callback"
)

var supportedVersions = []string{ProtocolVersion2026, ProtocolVersion202511, ProtocolVersion202506, ProtocolVersion2025, ProtocolVersion2024}

type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("mcp error %d: %s", e.Code, e.Message)
}

func NewRPCError(code int, msg string, data any) *RPCError {
	return &RPCError{Code: code, Message: msg, Data: data}
}

func CallbackError(reason, msg string) *RPCError {
	return &RPCError{
		Code:    CodeCallbackError,
		Message: msg,
		Data:    map[string]any{"reason": reason},
	}
}

type ToolResult struct {
	Content           []ContentItem `json:"content"`
	StructuredContent any           `json:"structuredContent,omitempty"`
	IsError           bool          `json:"isError,omitempty"`
}

type ContentItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type ToolDef struct {
	Name         string
	Title        string
	Description  string
	InputSchema  map[string]any
	OutputSchema map[string]any
	Annotations  map[string]any
	Handler      func(ctx context.Context, args json.RawMessage) (*ToolResult, error)
}

type ResourceDef struct {
	URI         string
	Name        string
	Description string
	MimeType    string
	Read        func(ctx context.Context) (string, error)
}

type EventDef struct {
	Name          string         `json:"name"`
	Description   string         `json:"description"`
	Delivery      []string       `json:"delivery"`
	InputSchema   map[string]any `json:"inputSchema"`
	PayloadSchema map[string]any `json:"payloadSchema"`
}

type SubscribeRequest struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Delivery  DeliveryTarget  `json:"delivery"`
	Cursor    *string         `json:"cursor"`
	TTLMs     *int64          `json:"ttlMs"`
	Meta      json.RawMessage `json:"_meta,omitempty"`
}

type DeliveryTarget struct {
	Mode   string `json:"mode"`
	URL    string `json:"url"`
	Secret string `json:"secret"`
}

type SubscribeResponse struct {
	ID            string  `json:"id"`
	RefreshBefore *string `json:"refreshBefore"`
	Cursor        *string `json:"cursor"`
	Truncated     bool    `json:"truncated"`
}

type UnsubscribeRequest struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Delivery  struct {
		Mode string `json:"mode"`
		URL  string `json:"url"`
	} `json:"delivery"`
	Meta json.RawMessage `json:"_meta,omitempty"`
}

type EventsHandler interface {
	ListEvents(ctx context.Context) ([]EventDef, error)
	Subscribe(ctx context.Context, req SubscribeRequest) (*SubscribeResponse, error)
	Unsubscribe(ctx context.Context, req UnsubscribeRequest) error
}

type ServerConfig struct {
	Name         string
	Version      string
	Instructions string
	Events       EventsHandler
	OnRPC        func(ctx context.Context, method string, rpcErr *RPCError)
}

type Server struct {
	cfg       ServerConfig
	tools     map[string]ToolDef
	toolOrder []string
	resources map[string]ResourceDef
	resOrder  []string
}

func NewServer(cfg ServerConfig) *Server {
	return &Server{
		cfg:       cfg,
		tools:     map[string]ToolDef{},
		resources: map[string]ResourceDef{},
	}
}

func (s *Server) RegisterTool(def ToolDef) {
	if _, exists := s.tools[def.Name]; !exists {
		s.toolOrder = append(s.toolOrder, def.Name)
	}
	s.tools[def.Name] = def
}

func (s *Server) RegisterResource(def ResourceDef) {
	if _, exists := s.resources[def.URI]; !exists {
		s.resOrder = append(s.resOrder, def.URI)
	}
	s.resources[def.URI] = def
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST, OPTIONS")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		mt, _, err := mime.ParseMediaType(ct)
		if err != nil || mt != "application/json" {
			rpcErr := NewRPCError(CodeInvalidRequest, "Content-Type must be application/json", nil)
			s.notifyRPC(r.Context(), "", rpcErr)
			writeJSONRPC(w, http.StatusUnsupportedMediaType, rpcResponse{
				JSONRPC: "2.0",
				Error:   rpcErr,
			})
			return
		}
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxRPCBodyBytes+1))
	if err != nil {
		rpcErr := NewRPCError(CodeParseError, "failed to read request body", nil)
		s.notifyRPC(r.Context(), "", rpcErr)
		writeJSONRPC(w, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			Error:   rpcErr,
		})
		return
	}
	if len(body) > MaxRPCBodyBytes {
		rpcErr := NewRPCError(CodeInvalidRequest, "request body exceeds 256 KiB limit", nil)
		s.notifyRPC(r.Context(), "", rpcErr)
		writeJSONRPC(w, http.StatusRequestEntityTooLarge, rpcResponse{
			JSONRPC: "2.0",
			Error:   rpcErr,
		})
		return
	}
	var req rpcRequest
	if err := decodeStrict(body, &req); err != nil {
		rpcErr := NewRPCError(CodeParseError, "invalid JSON-RPC payload", nil)
		s.notifyRPC(r.Context(), "", rpcErr)
		writeJSONRPC(w, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			Error:   rpcErr,
		})
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		rpcErr := NewRPCError(CodeInvalidRequest, "jsonrpc must be '2.0' and method is required", nil)
		s.notifyRPC(r.Context(), req.Method, rpcErr)
		writeJSONRPC(w, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      nullIfEmpty(req.ID),
			Error:   rpcErr,
		})
		return
	}
	isNotification := len(bytes.TrimSpace(req.ID)) == 0
	if isNotification {
		s.notifyRPC(r.Context(), req.Method, nil)
		w.WriteHeader(http.StatusAccepted)
		return
	}
	result, rpcErr := s.dispatch(r.Context(), req.Method, req.Params)
	s.notifyRPC(r.Context(), req.Method, rpcErr)
	if rpcErr != nil {
		writeJSONRPC(w, http.StatusOK, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   rpcErr,
		})
		return
	}
	writeJSONRPC(w, http.StatusOK, rpcResponse{
		JSONRPC: "2.0",
		ID:      req.ID,
		Result:  result,
	})
}

func (s *Server) notifyRPC(ctx context.Context, method string, rpcErr *RPCError) {
	if s.cfg.OnRPC != nil {
		s.cfg.OnRPC(ctx, method, rpcErr)
	}
}

func (s *Server) capabilities() map[string]any {
	caps := map[string]any{"tools": map[string]any{}}
	if len(s.resources) > 0 {
		caps["resources"] = map[string]any{}
	}
	if s.cfg.Events != nil {
		caps["events"] = map[string]any{}
	}
	return caps
}

func (s *Server) dispatch(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
	switch method {
	case "initialize":
		return s.handleInitialize(params)
	case "server/discover":
		return map[string]any{
			"resultType":        "complete",
			"supportedVersions": supportedVersions,
			"capabilities":      s.capabilities(),
			"serverInfo": map[string]any{
				"name":    s.cfg.Name,
				"version": s.cfg.Version,
			},
			"instructions": s.cfg.Instructions,
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return s.handleToolsList(), nil
	case "tools/call":
		return s.handleToolsCall(ctx, params)
	case "resources/list":
		return s.handleResourcesList(), nil
	case "resources/read":
		return s.handleResourcesRead(ctx, params)
	case "events/list":
		return s.handleEventsList(ctx)
	case "events/subscribe":
		return s.handleEventsSubscribe(ctx, params)
	case "events/unsubscribe":
		return s.handleEventsUnsubscribe(ctx, params)
	default:
		return nil, NewRPCError(CodeMethodNotFound, "unknown method: "+method, nil)
	}
}

func (s *Server) handleInitialize(params json.RawMessage) (any, *RPCError) {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if len(bytes.TrimSpace(params)) > 0 {
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, NewRPCError(CodeInvalidParams, "invalid initialize params", nil)
		}
	}
	ver := ProtocolVersion2025
	if slices.Contains(supportedVersions, p.ProtocolVersion) {
		ver = p.ProtocolVersion
	}
	return map[string]any{
		"protocolVersion": ver,
		"capabilities":    s.capabilities(),
		"serverInfo": map[string]any{
			"name":    s.cfg.Name,
			"version": s.cfg.Version,
		},
		"instructions": s.cfg.Instructions,
	}, nil
}

func (s *Server) handleToolsList() any {
	tools := make([]map[string]any, 0, len(s.toolOrder))
	for _, name := range s.toolOrder {
		def := s.tools[name]
		item := map[string]any{
			"name":        def.Name,
			"description": def.Description,
			"inputSchema": def.InputSchema,
		}
		if def.Title != "" {
			item["title"] = def.Title
		}
		if def.OutputSchema != nil {
			item["outputSchema"] = def.OutputSchema
		}
		if def.Annotations != nil {
			item["annotations"] = def.Annotations
		}
		tools = append(tools, item)
	}
	return map[string]any{"tools": tools}
}

func (s *Server) handleToolsCall(ctx context.Context, params json.RawMessage) (any, *RPCError) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Meta      json.RawMessage `json:"_meta,omitempty"`
	}
	if err := decodeStrict(params, &p); err != nil || p.Name == "" {
		return nil, NewRPCError(CodeInvalidParams, "tools/call requires name and arguments", nil)
	}
	def, ok := s.tools[p.Name]
	if !ok {
		return nil, NewRPCError(CodeMethodNotFound, "unknown tool: "+p.Name, nil)
	}
	args := p.Arguments
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage(`{}`)
	}
	if def.InputSchema != nil {
		if err := ValidateSchema(def.InputSchema, args); err != nil {
			return nil, NewRPCError(CodeInvalidParams, err.Error(), map[string]any{"code": "invalid_arguments"})
		}
	}
	res, err := def.Handler(ctx, args)
	if err != nil {
		if re, ok := errors.AsType[*RPCError](err); ok {
			return nil, re
		}
		return nil, NewRPCError(CodeInternalError, err.Error(), nil)
	}
	return res, nil
}

func (s *Server) handleResourcesList() any {
	list := make([]map[string]any, 0, len(s.resOrder))
	for _, uri := range s.resOrder {
		def := s.resources[uri]
		item := map[string]any{
			"uri":  def.URI,
			"name": def.Name,
		}
		if def.Description != "" {
			item["description"] = def.Description
		}
		if def.MimeType != "" {
			item["mimeType"] = def.MimeType
		}
		list = append(list, item)
	}
	return map[string]any{"resources": list}
}

func (s *Server) handleResourcesRead(ctx context.Context, params json.RawMessage) (any, *RPCError) {
	var p struct {
		URI  string          `json:"uri"`
		Meta json.RawMessage `json:"_meta,omitempty"`
	}
	if err := decodeStrict(params, &p); err != nil || p.URI == "" {
		return nil, NewRPCError(CodeInvalidParams, "resources/read requires uri", nil)
	}
	def, ok := s.resources[p.URI]
	if !ok {
		return nil, NewRPCError(CodeInvalidParams, "unknown resource: "+p.URI, nil)
	}
	text, err := def.Read(ctx)
	if err != nil {
		return nil, NewRPCError(CodeInternalError, err.Error(), nil)
	}
	mimeType := def.MimeType
	if mimeType == "" {
		mimeType = "text/markdown"
	}
	return map[string]any{
		"contents": []map[string]any{
			{"uri": def.URI, "mimeType": mimeType, "text": text},
		},
	}, nil
}

func (s *Server) handleEventsList(ctx context.Context) (any, *RPCError) {
	if s.cfg.Events == nil {
		return nil, NewRPCError(CodeMethodNotFound, "events capability not enabled", nil)
	}
	defs, err := s.cfg.Events.ListEvents(ctx)
	if err != nil {
		if re, ok := errors.AsType[*RPCError](err); ok {
			return nil, re
		}
		return nil, NewRPCError(CodeInternalError, err.Error(), nil)
	}
	return map[string]any{"events": defs}, nil
}

func (s *Server) handleEventsSubscribe(ctx context.Context, params json.RawMessage) (any, *RPCError) {
	if s.cfg.Events == nil {
		return nil, NewRPCError(CodeMethodNotFound, "events capability not enabled", nil)
	}
	var req SubscribeRequest
	if err := decodeStrict(params, &req); err != nil {
		return nil, NewRPCError(CodeInvalidParams, "invalid events/subscribe params", nil)
	}
	if req.Name == "" {
		return nil, NewRPCError(CodeInvalidParams, "event name is required", nil)
	}
	if req.Delivery.Mode != "webhook" {
		return nil, NewRPCError(CodeInvalidParams, "only webhook delivery mode is supported", nil)
	}
	if len(bytes.TrimSpace(req.Arguments)) == 0 {
		req.Arguments = json.RawMessage(`{}`)
	}
	resp, err := s.cfg.Events.Subscribe(ctx, req)
	if err != nil {
		if re, ok := errors.AsType[*RPCError](err); ok {
			return nil, re
		}
		return nil, NewRPCError(CodeInternalError, err.Error(), nil)
	}
	return resp, nil
}

func (s *Server) handleEventsUnsubscribe(ctx context.Context, params json.RawMessage) (any, *RPCError) {
	if s.cfg.Events == nil {
		return nil, NewRPCError(CodeMethodNotFound, "events capability not enabled", nil)
	}
	var req UnsubscribeRequest
	if err := decodeStrict(params, &req); err != nil {
		return nil, NewRPCError(CodeInvalidParams, "invalid events/unsubscribe params", nil)
	}
	if req.Name == "" || req.Delivery.Mode != "webhook" || req.Delivery.URL == "" {
		return nil, NewRPCError(CodeInvalidParams, "name, delivery.mode=webhook, and delivery.url are required", nil)
	}
	if len(bytes.TrimSpace(req.Arguments)) == 0 {
		req.Arguments = json.RawMessage(`{}`)
	}
	if err := s.cfg.Events.Unsubscribe(ctx, req); err != nil {
		if re, ok := errors.AsType[*RPCError](err); ok {
			return nil, re
		}
		return nil, NewRPCError(CodeInternalError, err.Error(), nil)
	}
	return map[string]any{}, nil
}

func decodeStrict(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return errors.New("trailing JSON data")
	}
	return nil
}

func nullIfEmpty(raw json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(raw)) == 0 {
		return json.RawMessage("null")
	}
	return raw
}

func writeJSONRPC(w http.ResponseWriter, status int, resp rpcResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(resp)
}

// ValidateSchema 对 JSON 载荷执行严格的子集校验（type、required、additionalProperties、enum、length、bounds、oneOf）。
func ValidateSchema(schema map[string]any, raw json.RawMessage) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	if err := dec.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return errors.New("trailing JSON data")
	}
	return validateValue("$", schema, val)
}

func validateValue(path string, schema map[string]any, val any) error {
	if oneOf, ok := schema["oneOf"].([]any); ok {
		return validateOneOf(path, oneOf, val)
	}
	if allowed, ok := schema["enum"].([]any); ok {
		if !slices.ContainsFunc(allowed, func(a any) bool { return fmt.Sprint(a) == fmt.Sprint(val) }) {
			return fmt.Errorf("%s has disallowed enum value", path)
		}
	}
	typ := schemaType(schema)
	if typ != "" && !matchesType(typ, schema["type"], val) {
		return fmt.Errorf("%s has invalid type (expected %v)", path, schema["type"])
	}
	switch x := val.(type) {
	case string:
		return validateString(path, schema, x)
	case json.Number:
		return validateNumber(path, schema, x)
	case []any:
		return validateArray(path, schema, x)
	case map[string]any:
		return validateObject(path, schema, x)
	}
	return nil
}

func validateOneOf(path string, oneOf []any, val any) error {
	matches := 0
	for _, sub := range oneOf {
		subMap, ok := sub.(map[string]any)
		if !ok {
			continue
		}
		if validateValue(path, subMap, val) == nil {
			matches++
		}
	}
	if matches != 1 {
		return fmt.Errorf("%s must match exactly one allowed schema (matched %d)", path, matches)
	}
	return nil
}

func validateString(path string, schema map[string]any, x string) error {
	if !utf8.ValidString(x) {
		return fmt.Errorf("%s must be valid UTF-8", path)
	}
	if minLen, ok := numProp(schema, "minLength"); ok && len(x) < int(minLen) {
		return fmt.Errorf("%s length must be >= %d", path, int(minLen))
	}
	if maxLen, ok := numProp(schema, "maxLength"); ok && len(x) > int(maxLen) {
		return fmt.Errorf("%s length must be <= %d", path, int(maxLen))
	}
	return nil
}

func validateNumber(path string, schema map[string]any, x json.Number) error {
	f, err := x.Float64()
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return fmt.Errorf("%s must be a finite number", path)
	}
	if minVal, ok := numProp(schema, "minimum"); ok && f < minVal {
		return fmt.Errorf("%s must be >= %v", path, minVal)
	}
	if maxVal, ok := numProp(schema, "maximum"); ok && f > maxVal {
		return fmt.Errorf("%s must be <= %v", path, maxVal)
	}
	return nil
}

func validateArray(path string, schema map[string]any, x []any) error {
	if minItems, ok := numProp(schema, "minItems"); ok && len(x) < int(minItems) {
		return fmt.Errorf("%s must have at least %d items", path, int(minItems))
	}
	if maxItems, ok := numProp(schema, "maxItems"); ok && len(x) > int(maxItems) {
		return fmt.Errorf("%s must have at most %d items", path, int(maxItems))
	}
	if itemSchema, ok := schema["items"].(map[string]any); ok {
		for i, it := range x {
			if err := validateValue(fmt.Sprintf("%s[%d]", path, i), itemSchema, it); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateObject(path string, schema map[string]any, x map[string]any) error {
	props, _ := schema["properties"].(map[string]any)
	if reqs, ok := toStringSlice(schema["required"]); ok {
		for _, rk := range reqs {
			if _, exists := x[rk]; !exists {
				return fmt.Errorf("%s.%s is required", path, rk)
			}
		}
	}
	addl, hasAddl := schema["additionalProperties"].(bool)
	for k, v := range x {
		ps, hasProp := props[k].(map[string]any)
		if !hasProp {
			if hasAddl && !addl {
				return fmt.Errorf("%s.%s is not allowed", path, k)
			}
			continue
		}
		if err := validateValue(path+"."+k, ps, v); err != nil {
			return err
		}
	}
	return nil
}

func schemaType(schema map[string]any) string {
	switch t := schema["type"].(type) {
	case string:
		return t
	case []string:
		return strings.Join(t, "|")
	case []any:
		parts := make([]string, 0, len(t))
		for _, v := range t {
			parts = append(parts, fmt.Sprint(v))
		}
		return strings.Join(parts, "|")
	default:
		return ""
	}
}

func matchesType(joined string, raw any, val any) bool {
	if _, ok := raw.(string); ok {
		return matchesSingleType(joined, val)
	}
	for part := range strings.SplitSeq(joined, "|") {
		if matchesSingleType(part, val) {
			return true
		}
	}
	return false
}

func matchesSingleType(typ string, val any) bool {
	switch typ {
	case "null":
		return val == nil
	case "boolean":
		_, ok := val.(bool)
		return ok
	case "string":
		_, ok := val.(string)
		return ok
	case "object":
		_, ok := val.(map[string]any)
		return ok
	case "array":
		_, ok := val.([]any)
		return ok
	case "number":
		_, ok := val.(json.Number)
		return ok
	case "integer":
		n, ok := val.(json.Number)
		if !ok {
			return false
		}
		_, err := n.Int64()
		return err == nil
	default:
		return true
	}
}

func numProp(schema map[string]any, key string) (float64, bool) {
	switch v := schema[key].(type) {
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case float64:
		return v, true
	case json.Number:
		f, err := v.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func toStringSlice(v any) ([]string, bool) {
	switch xs := v.(type) {
	case []string:
		return xs, true
	case []any:
		out := make([]string, 0, len(xs))
		for _, item := range xs {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	default:
		return nil, false
	}
}
