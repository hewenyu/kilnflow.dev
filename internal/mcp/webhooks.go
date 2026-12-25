package mcp

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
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
	HeaderWebhookID     = "webhook-id"
	HeaderWebhookTS     = "webhook-timestamp"
	HeaderWebhookSig    = "webhook-signature"
	HeaderSubID         = "mcp-subscription-id"
	WebhookSecretPrefix = "whsec_"
	MinWebhookSecretLen = 24
	MaxWebhookSecretLen = 128
	MaxWebhookPayload   = 256 << 10
	DefaultDialTimeout  = 5 * time.Second
	DefaultTLSTimeout   = 5 * time.Second
	DefaultHTTPTimeout  = 15 * time.Second
	maxResponseSnippet  = 1024
)

var nonPublicPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("ff00::/8"),
}

func ParseWebhookSecret(raw string) ([]byte, error) {
	trimmed := strings.TrimPrefix(strings.TrimSpace(raw), WebhookSecretPrefix)
	if trimmed == "" {
		return nil, errors.New("webhook secret is required")
	}
	key, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil {
		key, err = base64.RawStdEncoding.DecodeString(trimmed)
	}
	if err != nil {
		return nil, fmt.Errorf("webhook secret must be base64 encoded: %w", err)
	}
	if len(key) < MinWebhookSecretLen || len(key) > MaxWebhookSecretLen {
		return nil, fmt.Errorf("webhook secret must decode to %d-%d bytes", MinWebhookSecretLen, MaxWebhookSecretLen)
	}
	return key, nil
}

func ValidateCallbackURL(raw string, allowLoopback bool) (*url.URL, error) {
	if raw == "" {
		return nil, errors.New("callback URL is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("callback URL is invalid")
	}
	host := u.Hostname()
	if host == "" {
		return nil, errors.New("callback URL must include host")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(raw, "?#") {
		return nil, errors.New("callback URL must not contain credentials, query parameters, or fragments")
	}
	if u.Scheme == "https" {
		return u, nil
	}
	if allowLoopback && u.Scheme == "http" && isLoopbackHost(host) {
		return u, nil
	}
	return nil, errors.New("callback URL must be an absolute https URL")
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Unmap().IsLoopback()
}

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

func ValidatedDial(lookup LookupIPFunc, dial DialFunc, allowLoopback bool) DialFunc {
	check := func(ip netip.Addr) bool {
		if allowLoopback && ip.Unmap().IsLoopback() {
			return true
		}
		return IsPublicAddress(ip)
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		if addr, err := netip.ParseAddr(host); err == nil {
			if !check(addr) {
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
			if !check(ip) {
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

func NewWebhookClient(allowLoopback bool) *http.Client {
	dialer := &net.Dialer{Timeout: DefaultDialTimeout}
	return &http.Client{
		Timeout: DefaultHTTPTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         ValidatedDial(net.DefaultResolver.LookupNetIP, dialer.DialContext, allowLoopback),
			TLSHandshakeTimeout: DefaultTLSTimeout,
		},
	}
}

func SignWebhook(key []byte, eventID string, ts int64, body []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(eventID + "." + strconv.FormatInt(ts, 10) + "."))
	mac.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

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
	Key            []byte
	Body           []byte
	Now            time.Time
	AllowLoopback  bool
}

type DeliveryResult struct {
	Accepted bool
	Status   int
	Body     string
}

func SendWebhook(ctx context.Context, client *http.Client, d WebhookDelivery) (DeliveryResult, error) {
	if len(d.Body) > MaxWebhookPayload {
		return DeliveryResult{}, fmt.Errorf("event payload exceeds %d bytes", MaxWebhookPayload)
	}
	if d.EventID == "" || d.SubscriptionID == "" {
		return DeliveryResult{}, errors.New("eventID and subscriptionID are required")
	}
	if len(d.Key) == 0 {
		return DeliveryResult{}, errors.New("signing key is required")
	}
	if _, err := ValidateCallbackURL(d.URL, d.AllowLoopback); err != nil {
		return DeliveryResult{}, err
	}
	if client == nil {
		client = NewWebhookClient(d.AllowLoopback)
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
	req.Header.Set(HeaderWebhookSig, SignWebhook(d.Key, d.EventID, ts, d.Body))
	req.Header.Set(HeaderSubID, d.SubscriptionID)
	resp, err := client.Do(req)
	if err != nil {
		return DeliveryResult{}, err
	}
	defer resp.Body.Close()
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseSnippet))
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return DeliveryResult{Status: resp.StatusCode}, errors.New("webhook redirects are not allowed")
	}
	return DeliveryResult{
		Accepted: resp.StatusCode >= 200 && resp.StatusCode < 300,
		Status:   resp.StatusCode,
		Body:     string(snippet),
	}, nil
}
