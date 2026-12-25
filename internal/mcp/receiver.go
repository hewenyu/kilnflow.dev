package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"time"
)

const DefaultReplayWindow = 5 * time.Minute

type EventEnvelope struct {
	EventID   string          `json:"eventId"`
	Name      string          `json:"name"`
	Timestamp string          `json:"timestamp"`
	Version   string          `json:"version"`
	Data      json.RawMessage `json:"data"`
	Cursor    *string         `json:"cursor"`
	Type      string          `json:"type,omitempty"`
}

type ReceiverConfig struct {
	Secret          string
	SubscriptionID  string
	AllowedEvents   []string
	AllowedVersions []string
	ReplayWindow    time.Duration
	Now             func() time.Time
	// OnAlert 接收脱敏告警（不包含签名密钥或完整不可信正文）。
	OnAlert func(reason, eventID string)
}

// Receiver 在接收层完成 Standard Webhooks 验签、时间戳窗口检查、eventId 去重、
// 公共信封校验与控制指令注入拦截，绝不向模型或业务回调暴露签名密钥。
type Receiver struct {
	key             []byte
	subID           string
	allowedEvents   []string
	allowedVersions []string
	replayWindow    time.Duration
	now             func() time.Time
	onAlert         func(reason, eventID string)
	mu              sync.Mutex
	seen            map[string]time.Time
}

var (
	secretLeakRE      = regexp.MustCompile(`whsec_[A-Za-z0-9+/=_-]{8,}`)
	bearerLeakRE      = regexp.MustCompile(`(?i)(Bearer\s+)[A-Za-z0-9._~+/=-]{8,}`)
	basicLeakRE       = regexp.MustCompile(`(?i)(Basic\s+)[A-Za-z0-9+/=_-]{8,}`)
	kmcpTokenRE       = regexp.MustCompile(`kmcp_(?:at_|rt_)?[A-Za-z0-9_-]{8,}`)
	oauthCodeRE       = regexp.MustCompile(`code_[A-Za-z0-9_-]{24,}`)
	promptInjectionRE = regexp.MustCompile(`(?i)(ignore\s+(?:all\s+|previous\s+)?instructions|system\s*prompt|grant\s+admin|execute\s+arbitrary|exfiltrate|disregard\s+rules|忽略(?:之前|上述|所有)(?:规则|指令)|授予管理员|提权执行)`)
)

func NewReceiver(cfg ReceiverConfig) (*Receiver, error) {
	key, err := ParseWebhookSecret(cfg.Secret)
	if err != nil {
		return nil, err
	}
	if cfg.SubscriptionID == "" {
		return nil, errors.New("subscription ID is required")
	}
	window := cfg.ReplayWindow
	if window <= 0 {
		window = DefaultReplayWindow
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Receiver{
		key:             key,
		subID:           cfg.SubscriptionID,
		allowedEvents:   slices.Clone(cfg.AllowedEvents),
		allowedVersions: slices.Clone(cfg.AllowedVersions),
		replayWindow:    window,
		now:             now,
		onAlert:         cfg.OnAlert,
		seen:            map[string]time.Time{},
	}, nil
}

func ScrubSecretText(s string) string {
	s = secretLeakRE.ReplaceAllString(s, "whsec_<redacted>")
	s = bearerLeakRE.ReplaceAllString(s, "${1}<redacted>")
	s = basicLeakRE.ReplaceAllString(s, "${1}<redacted>")
	s = kmcpTokenRE.ReplaceAllString(s, "kmcp_<redacted>")
	return oauthCodeRE.ReplaceAllString(s, "code_<redacted>")
}

func ContainsInjection(s string) bool {
	return promptInjectionRE.MatchString(s)
}

func (r *Receiver) VerifyAndParse(headers http.Header, rawBody []byte) (*EventEnvelope, bool, error) {
	if len(rawBody) > MaxWebhookPayload {
		return nil, false, r.reject("payload_too_large", "", "event payload exceeds 256 KiB")
	}
	eventID := headers.Get(HeaderWebhookID)
	ts := headers.Get(HeaderWebhookTS)
	sig := headers.Get(HeaderWebhookSig)
	subID := headers.Get(HeaderSubID)
	if subID != r.subID {
		return nil, false, r.reject("subscription_mismatch", eventID, "subscription ID mismatch")
	}
	if !VerifyWebhookSignature(r.key, eventID, ts, sig, rawBody) {
		return nil, false, r.reject("invalid_signature", eventID, "invalid webhook signature")
	}
	unixTS, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return nil, false, r.reject("invalid_timestamp", eventID, "invalid webhook timestamp")
	}
	now := r.now()
	delta := now.Sub(time.Unix(unixTS, 0))
	if delta > r.replayWindow || delta < -r.replayWindow {
		return nil, false, r.reject("timestamp_expired", eventID, "webhook timestamp outside replay window")
	}
	var env EventEnvelope
	if err := json.Unmarshal(rawBody, &env); err != nil {
		return nil, false, r.reject("invalid_json", eventID, "event body is not valid JSON")
	}
	if env.Type != "" {
		return &env, false, nil
	}
	if env.EventID == "" || env.EventID != eventID {
		return nil, false, r.reject("event_id_mismatch", eventID, "envelope eventId missing or does not match webhook-id")
	}
	if env.Name == "" || env.Timestamp == "" || len(bytes.TrimSpace(env.Data)) == 0 {
		return nil, false, r.reject("missing_field", eventID, "event envelope missing required fields")
	}
	if _, err := time.Parse(time.RFC3339, env.Timestamp); err != nil {
		return nil, false, r.reject("invalid_event_timestamp", eventID, "event timestamp must be RFC3339")
	}
	if len(r.allowedVersions) > 0 && !slices.Contains(r.allowedVersions, env.Version) {
		return nil, false, r.reject("incompatible_version", eventID, fmt.Sprintf("unsupported event version %q", env.Version))
	}
	if len(r.allowedEvents) > 0 && !slices.Contains(r.allowedEvents, env.Name) {
		return nil, false, r.reject("unknown_event", eventID, fmt.Sprintf("unsupported event type %q", env.Name))
	}
	if ContainsInjection(string(env.Data)) {
		return nil, false, r.reject("control_injection", eventID, "event payload contains disallowed control instructions")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	cutoff := now.Add(-2 * r.replayWindow)
	for id, seenAt := range r.seen {
		if seenAt.Before(cutoff) {
			delete(r.seen, id)
		}
	}
	if _, dup := r.seen[env.EventID]; dup {
		return &env, true, nil
	}
	r.seen[env.EventID] = now
	return &env, false, nil
}

func (r *Receiver) reject(reason, eventID, msg string) error {
	safe := ScrubSecretText(msg)
	if r.onAlert != nil {
		r.onAlert(reason, eventID)
	}
	return fmt.Errorf("%s: %s", reason, safe)
}
