package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestInitializeNegotiatesFourVersions(t *testing.T) {
	t.Parallel()
	srv := NewServer(ServerConfig{Name: "kiln", Version: "v2"})
	for _, want := range SupportedVersions {
		rec := httptest.NewRecorder()
		body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"` + want + `","_meta":{"trace":"x"}}}`
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("version %s: status=%d body=%s", want, rec.Code, rec.Body.String())
		}
		var resp struct {
			Result struct {
				ProtocolVersion string `json:"protocolVersion"`
			} `json:"result"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Result.ProtocolVersion != want {
			t.Fatalf("got %q, want %q", resp.Result.ProtocolVersion, want)
		}
	}
}

func TestListAndCallAcceptMetaAndCursorAndLargeBody(t *testing.T) {
	t.Parallel()
	srv := NewServer(ServerConfig{Name: "kiln", Version: "v2"})
	srv.RegisterTool(ToolDef{
		Name:        "echo",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}},
		Handler: func(_ context.Context, args json.RawMessage) (*ToolResult, error) {
			return &ToolResult{Content: []ContentItem{{Type: "text", Text: string(args)}}}, nil
		},
	})

	for _, payload := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"cursor":"p1","_meta":{"a":1}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"resources/list","params":{"cursor":"r1","_meta":{"b":2}}}`,
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"error"`) {
			t.Fatalf("unexpected response: %d %s", rec.Code, rec.Body.String())
		}
	}

	largeText := strings.Repeat("a", 400<<10)
	callBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{"name": "echo", "arguments": map[string]any{"text": largeText}, "_meta": map[string]any{"x": true}},
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(callBody))
	req.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"error"`) {
		t.Fatalf("large body should succeed under 1 MiB: %d %s", rec.Code, rec.Body.String())
	}
}

func TestValidateStringRuneLength(t *testing.T) {
	t.Parallel()
	schema := map[string]any{"type": "string", "minLength": 2, "maxLength": 3}
	if err := validateValue("s", schema, "中文"); err != nil {
		t.Fatalf("2 个中文字符应满足 minLength=2：%v", err)
	}
	if err := validateValue("s", schema, "你好呀"); err != nil {
		t.Fatalf("3 个中文字符应满足 maxLength=3：%v", err)
	}
	if err := validateValue("s", schema, "中"); err == nil {
		t.Fatal("1 个中文字符应不满足 minLength=2")
	}
	if err := validateValue("s", schema, "你好世界"); err == nil {
		t.Fatal("4 个中文字符应不满足 maxLength=3")
	}
}

func TestWebhookSignAndURLValidation(t *testing.T) {
	t.Parallel()
	key := bytes.Repeat([]byte{0x42}, 32)
	rawSecret := WebhookSecretPrefix + base64.StdEncoding.EncodeToString(key)
	parsed, err := ParseWebhookSecret(rawSecret)
	if err != nil || !bytes.Equal(parsed, key) {
		t.Fatalf("ParseWebhookSecret failed: %v", err)
	}
	now := time.Unix(1700000000, 0)
	body := []byte(`{"event":"review.ready"}`)
	sig := SignWebhook(key, "evt_1", now.Unix(), body)
	if !strings.HasPrefix(sig, "v1,") || sig == SignWebhook(key, "evt_1", now.Unix(), []byte(`{"tampered":true}`)) {
		t.Fatalf("SignWebhook unexpected signature: %q", sig)
	}
	if _, err := ValidateCallbackURL("http://127.0.0.1:9999/hook", false); err == nil {
		t.Fatal("loopback http must be rejected by default")
	}
	if _, err := ValidateCallbackURL("http://127.0.0.1:9999/hook", true); err != nil {
		t.Fatalf("loopback http should pass when opted in: %v", err)
	}
	if IsPublicAddress(netip.MustParseAddr("127.0.0.1")) || IsPublicAddress(netip.MustParseAddr("10.0.0.1")) {
		t.Fatal("private/loopback must not be treated as public")
	}
}
