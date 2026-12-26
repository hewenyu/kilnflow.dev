package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestValidateSchemaEnumTypeStrictness(t *testing.T) {
	t.Parallel()
	schema := map[string]any{
		"enum": []any{float64(1), true, "ok"},
	}
	if err := ValidateSchema(schema, json.RawMessage(`"1"`)); err == nil {
		t.Fatal(`字符串 "1" 不应匹配数字枚举 1`)
	}
	if err := ValidateSchema(schema, json.RawMessage(`"true"`)); err == nil {
		t.Fatal(`字符串 "true" 不应匹配布尔枚举 true`)
	}
	if err := ValidateSchema(schema, json.RawMessage(`1`)); err != nil {
		t.Fatalf("数字 1 应匹配数字枚举 1：%v", err)
	}
	if err := ValidateSchema(schema, json.RawMessage(`true`)); err != nil {
		t.Fatalf("布尔 true 应匹配布尔枚举 true：%v", err)
	}
}

func TestIsPublicAddressRejectsSpecialIPv6(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"127.0.0.1",
		"10.0.0.1",
		"169.254.169.254",
		"::ffff:127.0.0.1",
		"2002:0a00:0001::1",
		"2001:0000:4136:e378:8000:63bf:3fff:fdd2",
		"2001:db8::1",
	} {
		addr := netip.MustParseAddr(raw)
		if IsPublicAddress(addr) {
			t.Errorf("%s 不应判定为公网地址", raw)
		}
	}
	if !IsPublicAddress(netip.MustParseAddr("93.184.216.34")) {
		t.Error("93.184.216.34 应判定为公网地址")
	}
}

func TestSendWebhookSignsAndRejectsRedirect(t *testing.T) {
	t.Parallel()
	var gotID, gotSig, gotSub string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotID = r.Header.Get(HeaderWebhookID)
		gotSig = r.Header.Get(HeaderWebhookSig)
		gotSub = r.Header.Get(HeaderSubID)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)

	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	t.Cleanup(redirect.Close)

	key := []byte("01234567890123456789012345678901")
	res, err := SendWebhook(context.Background(), NewWebhookClient(true), WebhookDelivery{
		SubscriptionID: "sub_1",
		URL:            target.URL,
		EventID:        "evt_1",
		Key:            key,
		Body:           []byte(`{"ok":true}`),
		Now:            time.Unix(1700000000, 0),
		AllowLoopback:  true,
	})
	if err != nil || !res.Accepted {
		t.Fatalf("SendWebhook failed: res=%+v err=%v", res, err)
	}
	if gotID != "evt_1" || gotSub != "sub_1" || !strings.HasPrefix(gotSig, "v1,") {
		t.Fatalf("签名头异常：id=%q sub=%q sig=%q", gotID, gotSub, gotSig)
	}

	rres, err := SendWebhook(context.Background(), NewWebhookClient(true), WebhookDelivery{
		SubscriptionID: "sub_1",
		URL:            redirect.URL,
		EventID:        "evt_2",
		Key:            key,
		Body:           []byte(`{"ok":true}`),
		Now:            time.Unix(1700000000, 0),
		AllowLoopback:  true,
	})
	if err == nil || !strings.Contains(err.Error(), "redirects") {
		t.Fatalf("重定向应被拒绝并返回错误，实际 err=%v", err)
	}
	if rres.Accepted || rres.Status != http.StatusFound {
		t.Fatalf("应拒绝跟随 302 重定向：%#v", rres)
	}
}
