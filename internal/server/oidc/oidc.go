// Package oidc 实现自托管 OIDC Issuer：按需在 Postgres 持久化 RS256 签名密钥（经 secretbox 信封加密），
// 暴露只读 Discovery 与 JWKS 端点，并签发短命 OIDC ID Token 供外部云 WIF 令牌交换使用。
package oidc

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/randtoken"
	"github.com/hewenyu/kilnflow.dev/internal/secretbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

const (
	algRS256             = "RS256"
	rsaKeyBits           = 2048
	defaultRetireWindow  = 24 * time.Hour
	defaultTokenTTL      = 5 * time.Minute
	maxTokenTTL          = time.Hour
	oidcPathPrefix       = "/oidc"
	discoveryPath        = oidcPathPrefix + "/.well-known/openid-configuration"
	jwksPath             = oidcPathPrefix + "/jwks.json"
	publicCacheControl   = "public, max-age=300"
	publicCacheTTL       = 30 * time.Second
	publicRateLimitBurst = 60
	publicRatePerSec     = 30
)

// KeyState 表示 OIDC 签名密钥的生命周期状态。
type KeyState string

const (
	KeyStateActive   KeyState = "active"
	KeyStateRetiring KeyState = "retiring"
	KeyStateRetired  KeyState = "retired"
)

var (
	// ErrInsecureIssuer 表示生产模式下 OIDC issuer 未使用 https://。
	ErrInsecureIssuer = errors.New("OIDC issuer 必须使用 https://")
	// ErrInvalidConfig 表示 OIDC 配置或签发参数无效。
	ErrInvalidConfig = errors.New("OIDC 配置无效")
	// ErrMasterKeyRequired 表示未提供有效的 32 字节 KILN_MASTER_KEY。
	ErrMasterKeyRequired = errors.New("未配置有效的 KILN_MASTER_KEY，无法加密 OIDC 签名密钥")
)

// Config 是自托管 OIDC Issuer 的构造配置。
type Config struct {
	PublicURL         string
	MasterKey         []byte
	AllowInsecureHTTP bool
	RetireWindow      time.Duration
	Now               func() time.Time
}

// PublicJWK 表示对外发布的 RSA 公钥 JWK（不含任何私钥参数）。
type PublicJWK struct {
	Kty string `json:"kty"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	N   string `json:"n"`
	E   string `json:"e"`
}

// JWKS 表示 RFC 7517 JSON Web Key Set 文档。
type JWKS struct {
	Keys []PublicJWK `json:"keys"`
}

// DiscoveryDocument 表示 OIDC Discovery 元数据文档。
type DiscoveryDocument struct {
	Issuer                           string   `json:"issuer"`
	JWKSURI                          string   `json:"jwks_uri"`
	IDTokenSigningAlgValuesSupported []string `json:"id_token_signing_alg_values_supported"`
	ResponseTypesSupported           []string `json:"response_types_supported"`
	SubjectTypesSupported            []string `json:"subject_types_supported"`
}

// KeyMeta 描述单把 OIDC 签名密钥的非敏感元信息。
type KeyMeta struct {
	Kid       string
	Alg       string
	State     KeyState
	CreatedAt time.Time
	RotatedAt *time.Time
	ExpiresAt *time.Time
}

// IssuerStatus 描述当前 OIDC Issuer 的状态快照（不含私钥）。
type IssuerStatus struct {
	IssuerURL   string
	JWKSURL     string
	Initialized bool
	ActiveKid   string
	Keys        []KeyMeta
}

type signingKey struct {
	meta KeyMeta
	priv *rsa.PrivateKey
	jwk  PublicJWK
}

type publicCacheSnapshot struct {
	valid     bool
	expiresAt time.Time
	hasActive bool
	jwksJSON  []byte
	discJSON  []byte
}

type publicRateLimiter struct {
	mu       sync.Mutex
	tokens   float64
	capacity float64
	rate     float64
	last     time.Time
}

func (l *publicRateLimiter) allow(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last.IsZero() {
		l.last = now
		l.tokens = l.capacity
	} else if elapsed := now.Sub(l.last).Seconds(); elapsed > 0 {
		l.tokens = min(l.capacity, l.tokens+elapsed*l.rate)
		l.last = now
	}
	if l.tokens < 1 {
		return false
	}
	l.tokens--
	return true
}

// Issuer 管理自托管 OIDC 签名密钥、只读 Discovery/JWKS HTTP 端点与短命 JWT 签发。
type Issuer struct {
	db                *store.DB
	publicURL         string
	issuerURL         string
	jwksURL           string
	masterKey         []byte
	allowInsecureHTTP bool
	retireWindow      time.Duration
	now               func() time.Time

	mu     sync.Mutex
	active *signingKey

	cacheMu     sync.Mutex
	cacheGen    uint64
	publicCache publicCacheSnapshot
	limiter     publicRateLimiter
}

// New 构造自托管 OIDC Issuer；密钥按需在数据库中初始化并复用。
func New(db *store.DB, cfg Config) *Issuer {
	pub := strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/")
	retireWindow := cfg.RetireWindow
	if retireWindow <= 0 {
		retireWindow = defaultRetireWindow
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	var issURL, jwksURL string
	if pub != "" {
		issURL = pub + oidcPathPrefix
		jwksURL = pub + jwksPath
	}
	return &Issuer{
		db:                db,
		publicURL:         pub,
		issuerURL:         issURL,
		jwksURL:           jwksURL,
		masterKey:         bytes.Clone(cfg.MasterKey),
		allowInsecureHTTP: cfg.AllowInsecureHTTP,
		retireWindow:      retireWindow,
		now:               nowFn,
		limiter: publicRateLimiter{
			capacity: publicRateLimitBurst,
			rate:     publicRatePerSec,
		},
	}
}

// IssuerURL 返回完整的 OIDC issuer 地址（<PublicURL>/oidc）。
func (i *Issuer) IssuerURL() string { return i.issuerURL }

// JWKSURL 返回公开的 JWKS 地址（<PublicURL>/oidc/jwks.json）。
func (i *Issuer) JWKSURL() string { return i.jwksURL }

// HTTPSReady 返回当前 PublicURL 是否满足生产模式 OIDC HTTPS 要求。
func (i *Issuer) HTTPSReady() bool { return i.validateIssuerURL() == nil }

func keyAAD(kid string) []byte {
	return fmt.Appendf(nil, "kiln-oidc-signing-key/v1\x00%s", kid)
}

func (i *Issuer) validateIssuerURL() error {
	if i.publicURL == "" {
		return fmt.Errorf("%w：缺少 KILN_PUBLIC_URL", ErrInvalidConfig)
	}
	u, err := url.Parse(i.issuerURL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%w：issuer 地址无效 %q", ErrInvalidConfig, i.issuerURL)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if i.allowInsecureHTTP {
			return nil
		}
		return fmt.Errorf("%w（当前为 %q）", ErrInsecureIssuer, i.issuerURL)
	default:
		return fmt.Errorf("%w：不支持的协议 %q", ErrInvalidConfig, u.Scheme)
	}
}

func (i *Issuer) checkMasterKey() error {
	if len(i.masterKey) != secretbox.KeySize {
		return ErrMasterKeyRequired
	}
	return nil
}

// EnsureActiveKey 确保数据库中存在一把 active 签名密钥，不存在时按需生成并信封加密持久化。
func (i *Issuer) EnsureActiveKey(ctx context.Context) (*KeyMeta, error) {
	sk, err := i.ensureSigningKey(ctx)
	if err != nil {
		return nil, err
	}
	meta := sk.meta
	return &meta, nil
}

// RotateKey 生成新 RS256 密钥成为 active，将旧 active 转为 retiring 并在重叠窗口内保留在 JWKS 中。
func (i *Issuer) RotateKey(ctx context.Context) (*KeyMeta, error) {
	return i.RotateKeyWithTx(ctx, nil)
}

// RotateKeyWithTx 执行密钥轮换，并在同一数据库事务提交前调用 onTx（用于同事务写审计日志）；提交成功后再刷新内存 active 密钥。
func (i *Issuer) RotateKeyWithTx(ctx context.Context, onTx func(context.Context, pgx.Tx, KeyMeta) error) (*KeyMeta, error) {
	if err := i.checkMasterKey(); err != nil {
		return nil, err
	}
	now := i.now().UTC()
	expiresAt := now.Add(i.retireWindow)

	nextKey, sealed, jwkBytes, err := i.generateKey(now)
	if err != nil {
		return nil, err
	}

	i.mu.Lock()
	defer i.mu.Unlock()

	err = i.db.Tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE oidc_signing_keys
			SET state='retired', private_key_ct='\x'::bytea, private_key_dek='\x'::bytea
			WHERE state='retiring' AND expires_at IS NOT NULL AND expires_at <= $1`, now); err != nil {
			return fmt.Errorf("归档过期 OIDC 密钥：%w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE oidc_signing_keys
			SET state='retiring', rotated_at=$1, expires_at=$2, private_key_ct='\x'::bytea, private_key_dek='\x'::bytea
			WHERE state='active'`, now, expiresAt); err != nil {
			return fmt.Errorf("切换旧 OIDC 密钥为 retiring：%w", err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO oidc_signing_keys (
			kid, alg, public_jwk, private_key_ct, private_key_dek, state, created_at
		) VALUES ($1,$2,$3,$4,$5,'active',$6)`,
			nextKey.meta.Kid, nextKey.meta.Alg, jwkBytes, sealed.Ciphertext, sealed.WrappedDEK, now); err != nil {
			return fmt.Errorf("写入新 OIDC 签名密钥：%w", err)
		}
		if onTx != nil {
			return onTx(ctx, tx, nextKey.meta)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	i.active = nextKey
	i.invalidatePublicCache()
	meta := nextKey.meta
	return &meta, nil
}

// RetireExpiredKeys 将已过重叠窗口的 retiring 密钥推进为 retired 并清空私钥密文，返回更新行数。
func (i *Issuer) RetireExpiredKeys(ctx context.Context) (int64, error) {
	now := i.now().UTC()
	tag, err := i.db.Exec(ctx, `UPDATE oidc_signing_keys
		SET state='retired', private_key_ct='\x'::bytea, private_key_dek='\x'::bytea
		WHERE state='retiring' AND expires_at IS NOT NULL AND expires_at <= $1`, now)
	if err != nil {
		return 0, fmt.Errorf("归档过期 OIDC 密钥：%w", err)
	}
	if tag.RowsAffected() > 0 {
		i.invalidatePublicCache()
	}
	return tag.RowsAffected(), nil
}

// Purge 归档已超过重叠窗口的 retiring 密钥，并删除过期早于 cutoff 的 retired 密钥行（供 retention 周期清理调用）。
func (i *Issuer) Purge(ctx context.Context, cutoff time.Time) (map[string]int64, error) {
	retired, err := i.RetireExpiredKeys(ctx)
	if err != nil {
		return nil, err
	}
	tag, err := i.db.Exec(ctx, `DELETE FROM oidc_signing_keys
		WHERE state='retired' AND expires_at IS NOT NULL AND expires_at < $1`, cutoff.UTC())
	if err != nil {
		return nil, fmt.Errorf("删除过期 OIDC 密钥：%w", err)
	}
	deleted := tag.RowsAffected()
	if retired == 0 && deleted == 0 {
		return nil, nil
	}
	res := make(map[string]int64, 2)
	if retired > 0 {
		res["oidc_retired_keys"] = retired
	}
	if deleted > 0 {
		res["oidc_deleted_keys"] = deleted
	}
	return res, nil
}

type jwtHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
	Kid string `json:"kid"`
}

type idTokenClaims struct {
	Iss string `json:"iss"`
	Sub string `json:"sub"`
	Aud string `json:"aud"`
	Iat int64  `json:"iat"`
	Exp int64  `json:"exp"`
	Jti string `json:"jti"`
}

// SignToken 签发短命 RS256 OIDC JWT（包含 iss、sub、aud、iat、exp、jti、kid）。
func (i *Issuer) SignToken(ctx context.Context, audience, subject string, ttl time.Duration) (string, error) {
	if err := i.validateIssuerURL(); err != nil {
		return "", err
	}
	audience = strings.TrimSpace(audience)
	subject = strings.TrimSpace(subject)
	if audience == "" {
		return "", fmt.Errorf("%w：audience 不能为空", ErrInvalidConfig)
	}
	if subject == "" {
		return "", fmt.Errorf("%w：subject 不能为空", ErrInvalidConfig)
	}
	if ttl <= 0 {
		ttl = defaultTokenTTL
	}
	if ttl > maxTokenTTL {
		return "", fmt.Errorf("%w：令牌有效期 %s 超过上限 %s", ErrInvalidConfig, ttl, maxTokenTTL)
	}

	sk, err := i.ensureSigningKey(ctx)
	if err != nil {
		return "", err
	}

	now := i.now().UTC()
	hdrBytes, err := json.Marshal(jwtHeader{
		Alg: sk.meta.Alg,
		Typ: "JWT",
		Kid: sk.meta.Kid,
	})
	if err != nil {
		return "", err
	}
	claimsBytes, err := json.Marshal(idTokenClaims{
		Iss: i.issuerURL,
		Sub: subject,
		Aud: audience,
		Iat: now.Unix(),
		Exp: now.Add(ttl).Unix(),
		Jti: randtoken.New(16),
	})
	if err != nil {
		return "", err
	}

	signingInput := base64.RawURLEncoding.EncodeToString(hdrBytes) + "." +
		base64.RawURLEncoding.EncodeToString(claimsBytes)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, sk.priv, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("RS256 签名失败：%w", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// PublishedJWKSJSON 只读返回当前已发布的 JWKS JSON；未初始化任何 active 密钥时返回 nil, nil。
func (i *Issuer) PublishedJWKSJSON(ctx context.Context) ([]byte, error) {
	doc, hasActive, err := i.loadPublishedJWKS(ctx)
	if err != nil {
		return nil, err
	}
	if !hasActive {
		return nil, nil
	}
	return json.MarshalIndent(doc, "", "  ")
}

// ExportJWKSJSON 确保已初始化签名密钥并返回标准 JWKS JSON，供离线验签（如 GCP --jwk-json-path）使用。
func (i *Issuer) ExportJWKSJSON(ctx context.Context) ([]byte, error) {
	if _, err := i.EnsureActiveKey(ctx); err != nil {
		return nil, err
	}
	doc, hasActive, err := i.loadPublishedJWKS(ctx)
	if err != nil {
		return nil, err
	}
	if !hasActive {
		return nil, errors.New("未找到可用的 OIDC 签名公钥")
	}
	return json.MarshalIndent(doc, "", "  ")
}

// Status 返回当前 OIDC Issuer 的状态与公钥元信息列表（不包含任何私钥）。
func (i *Issuer) Status(ctx context.Context) (IssuerStatus, error) {
	now := i.now().UTC()
	rows, err := i.db.Query(ctx, `SELECT kid, alg, state, created_at, rotated_at, expires_at
		FROM oidc_signing_keys
		ORDER BY CASE
			WHEN state='active' THEN 0
			WHEN state='retiring' AND (expires_at IS NULL OR expires_at > $1) THEN 1
			ELSE 2
		END, created_at DESC`, now)
	if err != nil {
		return IssuerStatus{}, err
	}
	defer rows.Close()

	st := IssuerStatus{
		IssuerURL: i.issuerURL,
		JWKSURL:   i.jwksURL,
	}
	for rows.Next() {
		var m KeyMeta
		if err := rows.Scan(&m.Kid, &m.Alg, &m.State, &m.CreatedAt, &m.RotatedAt, &m.ExpiresAt); err != nil {
			return IssuerStatus{}, err
		}
		if m.State == KeyStateRetiring && m.ExpiresAt != nil && !m.ExpiresAt.After(now) {
			m.State = KeyStateRetired
		}
		if m.State == KeyStateActive {
			st.Initialized = true
			st.ActiveKid = m.Kid
		}
		st.Keys = append(st.Keys, m)
	}
	return st, rows.Err()
}

// Register 在 HTTP 路由器上挂载只读 OIDC Discovery 与 JWKS 端点。
func (i *Issuer) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET "+discoveryPath, i.handleDiscovery)
	mux.HandleFunc("GET "+jwksPath, i.handleJWKS)
}

func (i *Issuer) handleDiscovery(w http.ResponseWriter, r *http.Request) {
	if !i.allowPublicRequest(w) {
		return
	}
	if i.validateIssuerURL() != nil {
		http.NotFound(w, r)
		return
	}
	snap, err := i.loadPublicSnapshot(r.Context())
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if !snap.hasActive || len(snap.discJSON) == 0 {
		http.NotFound(w, r)
		return
	}
	writePublicJSONBytes(w, snap.discJSON)
}

func (i *Issuer) handleJWKS(w http.ResponseWriter, r *http.Request) {
	if !i.allowPublicRequest(w) {
		return
	}
	snap, err := i.loadPublicSnapshot(r.Context())
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if !snap.hasActive || len(snap.jwksJSON) == 0 {
		http.NotFound(w, r)
		return
	}
	writePublicJSONBytes(w, snap.jwksJSON)
}

func (i *Issuer) allowPublicRequest(w http.ResponseWriter) bool {
	if !i.limiter.allow(i.now().UTC()) {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return false
	}
	return true
}

func (i *Issuer) invalidatePublicCache() {
	i.cacheMu.Lock()
	i.cacheGen++
	i.publicCache = publicCacheSnapshot{}
	i.cacheMu.Unlock()
}

func (i *Issuer) loadPublicSnapshot(ctx context.Context) (publicCacheSnapshot, error) {
	now := i.now().UTC()
	i.cacheMu.Lock()
	if i.publicCache.valid && now.Before(i.publicCache.expiresAt) {
		snap := i.publicCache
		i.cacheMu.Unlock()
		return snap, nil
	}
	gen := i.cacheGen
	i.cacheMu.Unlock()

	doc, hasActive, err := i.loadPublishedJWKS(ctx)
	if err != nil {
		return publicCacheSnapshot{}, err
	}
	snap := publicCacheSnapshot{
		valid:     true,
		expiresAt: now.Add(publicCacheTTL),
		hasActive: hasActive,
	}
	if hasActive {
		jwksJSON, err := json.Marshal(doc)
		if err != nil {
			return publicCacheSnapshot{}, err
		}
		snap.jwksJSON = jwksJSON
		if i.validateIssuerURL() == nil {
			discJSON, err := json.Marshal(DiscoveryDocument{
				Issuer:                           i.issuerURL,
				JWKSURI:                          i.jwksURL,
				IDTokenSigningAlgValuesSupported: []string{algRS256},
				ResponseTypesSupported:           []string{"id_token"},
				SubjectTypesSupported:            []string{"public"},
			})
			if err != nil {
				return publicCacheSnapshot{}, err
			}
			snap.discJSON = discJSON
		}
	}

	i.cacheMu.Lock()
	if i.cacheGen == gen {
		i.publicCache = snap
	}
	i.cacheMu.Unlock()
	return snap, nil
}

func writePublicJSONBytes(w http.ResponseWriter, b []byte) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", publicCacheControl)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
}

func (i *Issuer) loadPublishedJWKS(ctx context.Context) (JWKS, bool, error) {
	now := i.now().UTC()
	rows, err := i.db.Query(ctx, `SELECT state, public_jwk
		FROM oidc_signing_keys
		WHERE state='active' OR (state='retiring' AND (expires_at IS NULL OR expires_at > $1))
		ORDER BY CASE WHEN state='active' THEN 0 ELSE 1 END, created_at DESC`, now)
	if err != nil {
		return JWKS{}, false, err
	}
	defer rows.Close()

	var doc JWKS
	hasActive := false
	for rows.Next() {
		var (
			state KeyState
			raw   []byte
		)
		if err := rows.Scan(&state, &raw); err != nil {
			return JWKS{}, false, err
		}
		var jwk PublicJWK
		if err := json.Unmarshal(raw, &jwk); err != nil {
			return JWKS{}, false, fmt.Errorf("解析 OIDC 公钥 JWK 失败：%w", err)
		}
		if state == KeyStateActive {
			hasActive = true
		}
		doc.Keys = append(doc.Keys, jwk)
	}
	if err := rows.Err(); err != nil {
		return JWKS{}, false, err
	}
	return doc, hasActive, nil
}

func (i *Issuer) ensureSigningKey(ctx context.Context) (*signingKey, error) {
	if err := i.checkMasterKey(); err != nil {
		return nil, err
	}

	i.mu.Lock()
	defer i.mu.Unlock()

	if i.active != nil {
		return i.active, nil
	}
	if sk, err := i.loadActiveSigningKey(ctx); err == nil {
		i.active = sk
		i.invalidatePublicCache()
		return sk, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	now := i.now().UTC()
	candidate, sealed, jwkBytes, err := i.generateKey(now)
	if err != nil {
		return nil, err
	}
	if _, err := i.db.Exec(ctx, `INSERT INTO oidc_signing_keys (
		kid, alg, public_jwk, private_key_ct, private_key_dek, state, created_at
	) VALUES ($1,$2,$3,$4,$5,'active',$6) ON CONFLICT DO NOTHING`,
		candidate.meta.Kid, candidate.meta.Alg, jwkBytes, sealed.Ciphertext, sealed.WrappedDEK, now); err != nil {
		return nil, fmt.Errorf("持久化 OIDC 签名密钥：%w", err)
	}
	sk, err := i.loadActiveSigningKey(ctx)
	if err != nil {
		return nil, fmt.Errorf("读取 OIDC 签名密钥：%w", err)
	}
	i.active = sk
	i.invalidatePublicCache()
	return sk, nil
}

func (i *Issuer) loadActiveSigningKey(ctx context.Context) (*signingKey, error) {
	var (
		meta     KeyMeta
		jwkBytes []byte
		ct, dek  []byte
	)
	err := i.db.QueryRow(ctx, `SELECT kid, alg, public_jwk, private_key_ct, private_key_dek, state, created_at, rotated_at, expires_at
		FROM oidc_signing_keys WHERE state='active' LIMIT 1`).
		Scan(&meta.Kid, &meta.Alg, &jwkBytes, &ct, &dek, &meta.State, &meta.CreatedAt, &meta.RotatedAt, &meta.ExpiresAt)
	if err != nil {
		return nil, err
	}
	var jwk PublicJWK
	if err := json.Unmarshal(jwkBytes, &jwk); err != nil {
		return nil, fmt.Errorf("解析 OIDC 公钥 JWK（kid=%s）：%w", meta.Kid, err)
	}
	plainDER, err := secretbox.Open(i.masterKey, keyAAD(meta.Kid), secretbox.Sealed{Ciphertext: ct, WrappedDEK: dek})
	if err != nil {
		return nil, fmt.Errorf("解密 OIDC 签名私钥（kid=%s）：%w", meta.Kid, err)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(plainDER)
	if err != nil {
		return nil, fmt.Errorf("解析 OIDC 签名私钥（kid=%s）：%w", meta.Kid, err)
	}
	rsaKey, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("OIDC 签名私钥（kid=%s）不是 RSA 密钥", meta.Kid)
	}
	return &signingKey{meta: meta, priv: rsaKey, jwk: jwk}, nil
}

func (i *Issuer) generateKey(now time.Time) (*signingKey, secretbox.Sealed, []byte, error) {
	priv, err := rsa.GenerateKey(rand.Reader, rsaKeyBits)
	if err != nil {
		return nil, secretbox.Sealed{}, nil, fmt.Errorf("生成 RSA-2048 密钥失败：%w", err)
	}
	nEnc := base64.RawURLEncoding.EncodeToString(priv.N.Bytes())
	eEnc := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(priv.E)).Bytes())
	thumbInput := fmt.Sprintf(`{"e":%q,"kty":"RSA","n":%q}`, eEnc, nEnc)
	sum := sha256.Sum256([]byte(thumbInput))
	kid := base64.RawURLEncoding.EncodeToString(sum[:16])

	jwk := PublicJWK{
		Kty: "RSA",
		Use: "sig",
		Alg: algRS256,
		Kid: kid,
		N:   nEnc,
		E:   eEnc,
	}
	jwkBytes, err := json.Marshal(jwk)
	if err != nil {
		return nil, secretbox.Sealed{}, nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, secretbox.Sealed{}, nil, err
	}
	sealed, err := secretbox.Seal(i.masterKey, keyAAD(kid), der)
	if err != nil {
		return nil, secretbox.Sealed{}, nil, fmt.Errorf("加密 OIDC 私钥失败：%w", err)
	}
	sk := &signingKey{
		meta: KeyMeta{
			Kid:       kid,
			Alg:       algRS256,
			State:     KeyStateActive,
			CreatedAt: now,
		},
		priv: priv,
		jwk:  jwk,
	}
	return sk, sealed, jwkBytes, nil
}
