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
	ProtocolVersion20251125 = "2025-11-25"
	ProtocolVersion20250618 = "2025-06-18"
	ProtocolVersion20250326 = "2025-03-26"
	ProtocolVersion20241105 = "2024-11-05"
	MaxRPCBodyBytes         = 1 << 20
	CodeParseError          = -32700
	CodeInvalidRequest      = -32600
	CodeMethodNotFound      = -32601
	CodeInvalidParams       = -32602
	CodeInternalError       = -32603
	CodeUnauthorized        = -32001
	CodeForbidden           = -32003
	CodeConflict            = -32009
)

var SupportedVersions = []string{
	ProtocolVersion20251125,
	ProtocolVersion20250618,
	ProtocolVersion20250326,
	ProtocolVersion20241105,
}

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
	Meta      json.RawMessage `json:"_meta"`
}

type DeliveryTarget struct {
	Mode   string `json:"mode"`
	URL    string `json:"url"`
	Secret string `json:"secret"`
}

type SubscribeResponse struct {
	ID string `json:"id"`
}

type UnsubscribeRequest struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Delivery  struct {
		Mode string `json:"mode"`
		URL  string `json:"url"`
	} `json:"delivery"`
	Meta json.RawMessage `json:"_meta"`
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
}

type Server struct {
	cfg       ServerConfig
	tools     []ToolDef
	toolMap   map[string]ToolDef
	resources []ResourceDef
	resMap    map[string]ResourceDef
}

func NewServer(cfg ServerConfig) *Server {
	return &Server{
		cfg:     cfg,
		toolMap: map[string]ToolDef{},
		resMap:  map[string]ResourceDef{},
	}
}

func (s *Server) RegisterTool(def ToolDef) {
	s.tools = append(s.tools, def)
	s.toolMap[def.Name] = def
}

func (s *Server) RegisterResource(def ResourceDef) {
	s.resources = append(s.resources, def)
	s.resMap[def.URI] = def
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
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || ct != "application/json" {
		writeJSONRPC(w, http.StatusUnsupportedMediaType, rpcResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   NewRPCError(CodeInvalidRequest, "Content-Type must be application/json", nil),
		})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxRPCBodyBytes+1))
	if err != nil {
		writeJSONRPC(w, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   NewRPCError(CodeParseError, "failed to read request body", nil),
		})
		return
	}
	if len(body) > MaxRPCBodyBytes {
		writeJSONRPC(w, http.StatusRequestEntityTooLarge, rpcResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   NewRPCError(CodeInvalidRequest, "request body too large", nil),
		})
		return
	}
	var req rpcRequest
	if err := decodeStrict(body, &req); err != nil {
		writeJSONRPC(w, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   NewRPCError(CodeParseError, "invalid JSON-RPC payload", nil),
		})
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		writeJSONRPC(w, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      nullIfEmpty(req.ID),
			Error:   NewRPCError(CodeInvalidRequest, "jsonrpc 2.0 and method are required", nil),
		})
		return
	}
	if len(bytes.TrimSpace(req.ID)) == 0 && strings.HasPrefix(req.Method, "notifications/") {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	result, rpcErr := s.dispatch(r.Context(), req.Method, req.Params)
	resp := rpcResponse{JSONRPC: "2.0", ID: nullIfEmpty(req.ID), Result: result, Error: rpcErr}
	writeJSONRPC(w, http.StatusOK, resp)
}

func (s *Server) dispatch(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
	switch method {
	case "initialize":
		return s.handleInitialize(params)
	case "notifications/initialized":
		return map[string]any{}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return s.handleToolsList(params)
	case "tools/call":
		return s.handleToolsCall(ctx, params)
	case "resources/list":
		return s.handleResourcesList(params)
	case "resources/read":
		return s.handleResourcesRead(ctx, params)
	case "events/list":
		return s.handleEventsList(ctx, params)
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
		ProtocolVersion string          `json:"protocolVersion"`
		Capabilities    json.RawMessage `json:"capabilities"`
		ClientInfo      json.RawMessage `json:"clientInfo"`
		Meta            json.RawMessage `json:"_meta"`
	}
	if len(bytes.TrimSpace(params)) > 0 {
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, NewRPCError(CodeInvalidParams, "invalid initialize params", nil)
		}
	}
	version := ProtocolVersion20251125
	if slices.Contains(SupportedVersions, p.ProtocolVersion) {
		version = p.ProtocolVersion
	}
	caps := map[string]any{
		"tools":     map[string]any{},
		"resources": map[string]any{},
	}
	if s.cfg.Events != nil {
		caps["events"] = map[string]any{}
	}
	return map[string]any{
		"protocolVersion": version,
		"capabilities":    caps,
		"serverInfo": map[string]any{
			"name":    s.cfg.Name,
			"version": s.cfg.Version,
		},
		"instructions": s.cfg.Instructions,
	}, nil
}

type listParams struct {
	Cursor *string         `json:"cursor"`
	Meta   json.RawMessage `json:"_meta"`
}

func decodeOptionalParams(params json.RawMessage, dst any) *RPCError {
	if len(bytes.TrimSpace(params)) == 0 {
		return nil
	}
	if err := decodeStrict(params, dst); err != nil {
		return NewRPCError(CodeInvalidParams, "invalid params: "+err.Error(), nil)
	}
	return nil
}

func (s *Server) handleToolsList(params json.RawMessage) (any, *RPCError) {
	var p listParams
	if rpcErr := decodeOptionalParams(params, &p); rpcErr != nil {
		return nil, rpcErr
	}
	out := make([]map[string]any, 0, len(s.tools))
	for _, t := range s.tools {
		item := map[string]any{
			"name":        t.Name,
			"description": t.Description,
			"inputSchema": t.InputSchema,
		}
		if t.Title != "" {
			item["title"] = t.Title
		}
		if t.OutputSchema != nil {
			item["outputSchema"] = t.OutputSchema
		}
		if t.Annotations != nil {
			item["annotations"] = t.Annotations
		}
		out = append(out, item)
	}
	return map[string]any{"tools": out}, nil
}

func (s *Server) handleToolsCall(ctx context.Context, params json.RawMessage) (any, *RPCError) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Meta      json.RawMessage `json:"_meta"`
	}
	if err := decodeStrict(params, &p); err != nil {
		return nil, NewRPCError(CodeInvalidParams, "invalid tools/call params", nil)
	}
	def, ok := s.toolMap[p.Name]
	if !ok {
		return nil, NewRPCError(CodeMethodNotFound, "unknown tool: "+p.Name, nil)
	}
	args := p.Arguments
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage(`{}`)
	}
	if def.InputSchema != nil {
		if err := ValidateSchema(def.InputSchema, args); err != nil {
			return nil, NewRPCError(CodeInvalidParams, err.Error(), nil)
		}
	}
	res, err := def.Handler(ctx, args)
	if err != nil {
		if re, ok := errors.AsType[*RPCError](err); ok {
			return nil, re
		}
		return &ToolResult{
			Content: []ContentItem{{Type: "text", Text: err.Error()}},
			IsError: true,
		}, nil
	}
	return res, nil
}

func (s *Server) handleResourcesList(params json.RawMessage) (any, *RPCError) {
	var p listParams
	if rpcErr := decodeOptionalParams(params, &p); rpcErr != nil {
		return nil, rpcErr
	}
	out := make([]map[string]any, 0, len(s.resources))
	for _, res := range s.resources {
		out = append(out, map[string]any{
			"uri":         res.URI,
			"name":        res.Name,
			"description": res.Description,
			"mimeType":    res.MimeType,
		})
	}
	return map[string]any{"resources": out}, nil
}

func (s *Server) handleResourcesRead(ctx context.Context, params json.RawMessage) (any, *RPCError) {
	var p struct {
		URI  string          `json:"uri"`
		Meta json.RawMessage `json:"_meta"`
	}
	if err := decodeStrict(params, &p); err != nil {
		return nil, NewRPCError(CodeInvalidParams, "invalid resources/read params", nil)
	}
	def, ok := s.resMap[p.URI]
	if !ok {
		return nil, NewRPCError(CodeInvalidParams, "unknown resource: "+p.URI, nil)
	}
	text, err := def.Read(ctx)
	if err != nil {
		return nil, NewRPCError(CodeInternalError, err.Error(), nil)
	}
	return map[string]any{
		"contents": []map[string]any{{
			"uri":      def.URI,
			"mimeType": def.MimeType,
			"text":     text,
		}},
	}, nil
}

func (s *Server) handleEventsList(ctx context.Context, params json.RawMessage) (any, *RPCError) {
	if s.cfg.Events == nil {
		return nil, NewRPCError(CodeMethodNotFound, "events capability not enabled", nil)
	}
	var p listParams
	if rpcErr := decodeOptionalParams(params, &p); rpcErr != nil {
		return nil, rpcErr
	}
	events, err := s.cfg.Events.ListEvents(ctx)
	if err != nil {
		return nil, NewRPCError(CodeInternalError, err.Error(), nil)
	}
	return map[string]any{"events": events}, nil
}

func (s *Server) handleEventsSubscribe(ctx context.Context, params json.RawMessage) (any, *RPCError) {
	if s.cfg.Events == nil {
		return nil, NewRPCError(CodeMethodNotFound, "events capability not enabled", nil)
	}
	var req SubscribeRequest
	if err := decodeStrict(params, &req); err != nil {
		return nil, NewRPCError(CodeInvalidParams, "invalid events/subscribe params", nil)
	}
	if req.Name == "" || req.Delivery.Mode != "webhook" {
		return nil, NewRPCError(CodeInvalidParams, "name and delivery.mode=webhook are required", nil)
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
		if !slices.ContainsFunc(allowed, func(a any) bool { return jsonEnumEqual(a, val) }) {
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

func jsonEnumEqual(allowed, val any) bool {
	if allowed == nil || val == nil {
		return allowed == nil && val == nil
	}
	switch a := allowed.(type) {
	case string:
		b, ok := val.(string)
		return ok && a == b
	case bool:
		b, ok := val.(bool)
		return ok && a == b
	case json.Number:
		b, ok := val.(json.Number)
		return ok && a.String() == b.String()
	case float64:
		switch b := val.(type) {
		case float64:
			return a == b
		case json.Number:
			f, err := b.Float64()
			return err == nil && a == f
		}
		return false
	case int:
		return jsonEnumEqual(float64(a), val)
	case int64:
		return jsonEnumEqual(float64(a), val)
	default:
		return fmt.Sprint(allowed) == fmt.Sprint(val)
	}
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
	runeLen := utf8.RuneCountInString(x)
	if minLen, ok := numProp(schema, "minLength"); ok && runeLen < int(minLen) {
		return fmt.Errorf("%s length must be >= %d", path, int(minLen))
	}
	if maxLen, ok := numProp(schema, "maxLength"); ok && runeLen > int(maxLen) {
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

func matchesType(joined string, raw, val any) bool {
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
