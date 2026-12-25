package mcp

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	WebhookSecretPrefix = "whsec_"
	MinWebhookSecretLen = 24
	MaxWebhookSecretLen = 64
	MaxWebhookPayload   = 256 << 10
	DefaultHTTPTimeout  = 10 * time.Second
	DefaultDialTimeout  = 5 * time.Second
	DefaultTLSTimeout   = 5 * time.Second
	HeaderWebhookID     = "webhook-id"
	HeaderWebhookTS     = "webhook-timestamp"
	HeaderWebhookSig    = "webhook-signature"
	HeaderSubID         = "X-MCP-Subscription-Id"
	challengeBytesLen   = 24
	maxChallengeBody    = 16 << 10
)

var nonPublicPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

// ParseWebhookSecret 校验 whsec_ 前缀及 base64 解码后的 24–64 字节密钥长度，错误中不回显密钥。
func ParseWebhookSecret(secret string) ([]byte, error) {
	if !strings.HasPrefix(secret, WebhookSecretPrefix) {
		return nil, errors.New("webhook secret must start with whsec_")
	}
	encoded := strings.TrimPrefix(secret, WebhookSecretPrefix)
	key, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return nil, errors.New("webhook secret must be valid standard base64")
	}
	if len(key) < MinWebhookSecretLen || len(key) > MaxWebhookSecretLen {
		return nil, fmt.Errorf("webhook secret must decode to %d-%d bytes", MinWebhookSecretLen, MaxWebhookSecretLen)
	}
	return key, nil
}

// ValidateCallbackURL 校验订阅回调 URL 必须为无用户信息、无查询参数、无 fragment 的绝对 HTTPS 地址。
func ValidateCallbackURL(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, errors.New("callback URL is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("callback URL is invalid")
	}
	if u.Scheme != "https" || u.Hostname() == "" {
		return nil, errors.New("callback URL must be an absolute https URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(raw, "?#") {
		return nil, errors.New("callback URL must not contain credentials, query parameters, or fragments")
	}
	return u, nil
}

// IsPublicAddress 判断 IP 是否为公网单播地址。
func IsPublicAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	for _, p := range nonPublicPrefixes {
		if p.Contains(ip) {
			return false
		}
	}
	return ip.Is4() || netip.MustParsePrefix("2000::/3").Contains(ip)
}

type (
	LookupIPFunc func(ctx context.Context, network, host string) ([]netip.Addr, error)
	DialFunc     func(ctx context.Context, network, address string) (net.Conn, error)
)

// ValidatedDial 在连接时解析并校验全部目标 IP，直接连接校验过的 IP 以防 DNS 重绑定。
func ValidatedDial(lookup LookupIPFunc, dial DialFunc) DialFunc {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		if addr, err := netip.ParseAddr(host); err == nil {
			if !IsPublicAddress(addr) {
				return nil, errors.New("webhook destination address is not public")
			}
			return dial(ctx, network, net.JoinHostPort(addr.String(), port))
		}
		ips, err := lookup(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, errors.New("webhook hostname resolved to no addresses")
		}
		for _, ip := range ips {
			if !IsPublicAddress(ip) {
				return nil, errors.New("webhook destination address is not public")
			}
		}
		var errs []error
		for _, ip := range ips {
			conn, err := dial(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			errs = append(errs, err)
			if ctx.Err() != nil {
				break
			}
		}
		return nil, errors.Join(errs...)
	}
}

// NewWebhookClient 返回禁用代理、禁止重定向并在连接时校验公网地址的 HTTP 客户端。
func NewWebhookClient() *http.Client {
	dialer := &net.Dialer{Timeout: DefaultDialTimeout}
	return &http.Client{
		Timeout: DefaultHTTPTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         ValidatedDial(net.DefaultResolver.LookupNetIP, dialer.DialContext),
			TLSHandshakeTimeout: DefaultTLSTimeout,
		},
	}
}

// SignWebhook 按 Standard Webhooks 规范为原始请求体生成单个 v1 签名。
func SignWebhook(key []byte, eventID string, ts int64, body []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(eventID + "." + strconv.FormatInt(ts, 10) + "."))
	mac.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// SignWebhookMulti 支持密钥轮换窗口内用新旧两把密钥输出空格分隔的双签名。
func SignWebhookMulti(keys [][]byte, eventID string, ts int64, body []byte) string {
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		if len(k) == 0 {
			continue
		}
		parts = append(parts, SignWebhook(k, eventID, ts, body))
	}
	return strings.Join(parts, " ")
}

// VerifyWebhookSignature 以常量时间校验 Standard Webhooks 的 v1 签名头。
func VerifyWebhookSignature(key []byte, eventID, ts, sigHeader string, body []byte) bool {
	if len(key) == 0 || eventID == "" || ts == "" || sigHeader == "" {
		return false
	}
	unixTS, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	want := []byte(SignWebhook(key, eventID, unixTS, body))
	for part := range strings.FieldsSeq(sigHeader) {
		if subtle.ConstantTimeCompare([]byte(part), want) == 1 {
			return true
		}
	}
	return false
}

type WebhookDelivery struct {
	SubscriptionID string
	URL            string
	EventID        string
	Keys           [][]byte
	Body           []byte
	Now            time.Time
}

type DeliveryResult struct {
	Accepted bool
	Status   int
	Body     string
}

// SendWebhook 发送单条签名 webhook 请求，拒绝超过 256 KiB 的载荷和任何 3xx 重定向。
func SendWebhook(ctx context.Context, client *http.Client, d WebhookDelivery) (DeliveryResult, error) {
	if len(d.Body) > MaxWebhookPayload {
		return DeliveryResult{}, fmt.Errorf("event payload exceeds %d bytes", MaxWebhookPayload)
	}
	if d.EventID == "" || d.SubscriptionID == "" {
		return DeliveryResult{}, errors.New("eventID and subscriptionID are required")
	}
	if len(d.Keys) == 0 {
		return DeliveryResult{}, errors.New("at least one signing key is required")
	}
	if _, err := ValidateCallbackURL(d.URL); err != nil {
		return DeliveryResult{}, err
	}
	if client == nil {
		client = NewWebhookClient()
	}
	now := d.Now
	if now.IsZero() {
		now = time.Now()
	}
	ts := now.Unix()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.URL, bytes.NewReader(d.Body))
	if err != nil {
		return DeliveryResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderWebhookID, d.EventID)
	req.Header.Set(HeaderWebhookTS, strconv.FormatInt(ts, 10))
	req.Header.Set(HeaderWebhookSig, SignWebhookMulti(d.Keys, d.EventID, ts, d.Body))
	req.Header.Set(HeaderSubID, d.SubscriptionID)
	resp, err := client.Do(req)
	if err != nil {
		return DeliveryResult{}, err
	}
	defer resp.Body.Close()
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxChallengeBody))
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return DeliveryResult{Status: resp.StatusCode}, errors.New("webhook redirects are not allowed")
	}
	return DeliveryResult{
		Accepted: resp.StatusCode >= 200 && resp.StatusCode < 300,
		Status:   resp.StatusCode,
		Body:     string(snippet),
	}, nil
}

// VerifyCallback 发送一次性签名 challenge 并以常量时间比对响应回显。
func VerifyCallback(ctx context.Context, client *http.Client, subID, callbackURL string, key []byte, now time.Time) error {
	rawChallenge := make([]byte, challengeBytesLen)
	if _, err := rand.Read(rawChallenge); err != nil {
		return fmt.Errorf("generate challenge: %w", err)
	}
	challenge := hex.EncodeToString(rawChallenge)
	idBytes := make([]byte, 12)
	if _, err := rand.Read(idBytes); err != nil {
		return fmt.Errorf("generate verification id: %w", err)
	}
	eventID := "msg_verification_" + hex.EncodeToString(idBytes)
	body, err := json.Marshal(map[string]string{
		"type":      "verification",
		"challenge": challenge,
	})
	if err != nil {
		return err
	}
	res, err := SendWebhook(ctx, client, WebhookDelivery{
		SubscriptionID: subID,
		URL:            callbackURL,
		EventID:        eventID,
		Keys:           [][]byte{key},
		Body:           body,
		Now:            now,
	})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "Timeout") {
			return CallbackError(ReasonCallbackTimeout, "callback verification timed out")
		}
		return CallbackError(ReasonCallbackRejected, "callback verification failed: "+err.Error())
	}
	if !res.Accepted {
		return CallbackError(ReasonChallengeFailed, fmt.Sprintf("callback verification returned HTTP %d", res.Status))
	}
	var echo struct {
		Challenge string `json:"challenge"`
	}
	if err := json.Unmarshal([]byte(res.Body), &echo); err != nil {
		return CallbackError(ReasonChallengeFailed, "callback verification response is not valid JSON")
	}
	if subtle.ConstantTimeCompare([]byte(echo.Challenge), []byte(challenge)) != 1 {
		return CallbackError(ReasonChallengeFailed, "callback challenge mismatch")
	}
	return nil
}
