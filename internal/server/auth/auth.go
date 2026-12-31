// Package auth 管理 Server 的签名密钥（PLAN #9.3）：Runner access token 的签发与校验、
// CAS 预签名 URL、Dashboard 会话签名、CLI admin token 的校验，以及 Runner 注册令牌的创建。
package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/randtoken"
	"github.com/hewenyu/kilnflow.dev/internal/secretbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

const (
	tokenKeyName = "runner_token_key"
	casKeyName   = "cas_url_key"
	encKeyPrefix = "enc:v1:"
)

type sealedKVValue struct {
	Ciphertext []byte `json:"ciphertext"`
	WrappedDEK []byte `json:"wrapped_dek"`
}

// Keys 持有 Server 的签名密钥和 admin token。
type Keys struct {
	// tokenKey 用于签发 Runner access token 和 Dashboard 会话。
	tokenKey []byte
	// casKey 用于 CAS 预签名 URL。
	casKey     []byte
	adminToken string
}

// NewKeys 用给定的密钥和 admin token 创建 Keys，不读写数据库（供其他包的测试使用；Server 用 Load）。
func NewKeys(tokenKey, casKey []byte, adminToken string) *Keys {
	return &Keys{tokenKey: tokenKey, casKey: casKey, adminToken: adminToken}
}

// Load 从数据库读取（首次启动时经 secretbox 加密写入）签名密钥；历史明文密钥会在读取时保留原值并就地升级为密文。
func Load(ctx context.Context, db *store.DB, masterKey []byte, adminToken string) (*Keys, error) {
	k := &Keys{adminToken: adminToken}
	var err error
	if k.tokenKey, err = loadSecretKey(ctx, db, masterKey, tokenKeyName); err != nil {
		return nil, err
	}
	if k.casKey, err = loadSecretKey(ctx, db, masterKey, casKeyName); err != nil {
		return nil, err
	}
	return k, nil
}

func authKeyAAD(name string) []byte {
	return secretbox.AAD("kv", 0, name)
}

func sealKVKey(masterKey []byte, name string, plain []byte) (string, error) {
	sealed, err := secretbox.Seal(masterKey, authKeyAAD(name), plain)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(sealedKVValue{
		Ciphertext: sealed.Ciphertext,
		WrappedDEK: sealed.WrappedDEK,
	})
	if err != nil {
		return "", err
	}
	return encKeyPrefix + base64.StdEncoding.EncodeToString(raw), nil
}

func openKVKey(masterKey []byte, name, stored string) ([]byte, error) {
	encoded, ok := strings.CutPrefix(stored, encKeyPrefix)
	if !ok {
		return nil, errors.New("缺少加密前缀")
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("解码密文失败：%w", err)
	}
	var v sealedKVValue
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("解析密文结构失败：%w", err)
	}
	return secretbox.Open(masterKey, authKeyAAD(name), secretbox.Sealed{
		Ciphertext: v.Ciphertext,
		WrappedDEK: v.WrappedDEK,
	})
}

func loadSecretKey(ctx context.Context, db *store.DB, masterKey []byte, name string) ([]byte, error) {
	candidate, err := sealKVKey(masterKey, name, []byte(randtoken.New(32)))
	if err != nil {
		return nil, fmt.Errorf("加密密钥 %s：%w", name, err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO kv (key, value) VALUES ($1,$2) ON CONFLICT DO NOTHING`, name, candidate); err != nil {
		return nil, fmt.Errorf("生成密钥 %s：%w", name, err)
	}
	var stored string
	if err := db.QueryRow(ctx, `SELECT value FROM kv WHERE key=$1`, name).Scan(&stored); err != nil {
		return nil, fmt.Errorf("读取密钥 %s：%w", name, err)
	}
	if strings.HasPrefix(stored, encKeyPrefix) {
		plain, err := openKVKey(masterKey, name, stored)
		if err != nil {
			return nil, fmt.Errorf("解密密钥 %s：%w", name, err)
		}
		return plain, nil
	}
	plain := []byte(stored)
	upgraded, err := sealKVKey(masterKey, name, plain)
	if err != nil {
		return nil, fmt.Errorf("加密迁移密钥 %s：%w", name, err)
	}
	if _, err := db.Exec(ctx, `UPDATE kv SET value=$1 WHERE key=$2 AND value=$3`, upgraded, name, stored); err != nil {
		return nil, fmt.Errorf("升级密钥 %s 为密文：%w", name, err)
	}
	return plain, nil
}

// Claims 是 access token 携带的声明。
type Claims struct {
	Sub   int64  `json:"sub"`
	Exp   int64  `json:"exp"`
	Aud   string `json:"aud"`
	KeyFP string `json:"kfp,omitempty"`
}

const publicKeyFingerprintBytes = 16

func PublicKeyFingerprint(pub []byte) string {
	if len(pub) == 0 {
		return ""
	}
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:publicKeyFingerprintBytes])
}

// SignToken 签发 token。
func (k *Keys) SignToken(c Claims) string {
	body := base64.RawURLEncoding.EncodeToString(store.MustJSON(c))
	m := hmac.New(sha256.New, k.tokenKey)
	m.Write([]byte(body))
	return body + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// VerifyToken 校验 token 的签名、用途（aud）和有效期。
func (k *Keys) VerifyToken(tok, aud string) (*Claims, error) {
	body, sig, ok := strings.Cut(tok, ".")
	if !ok {
		return nil, errors.New("token 格式错误")
	}
	m := hmac.New(sha256.New, k.tokenKey)
	m.Write([]byte(body))
	want := base64.RawURLEncoding.EncodeToString(m.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(sig), []byte(want)) != 1 {
		return nil, errors.New("token 签名无效")
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return nil, fmt.Errorf("token 格式错误：%w", err)
	}
	var c Claims
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("token 内容无法解析：%w", err)
	}
	if c.Aud != aud {
		return nil, errors.New("token 用途不符")
	}
	if time.Now().Unix() > c.Exp {
		return nil, errors.New("token 已过期")
	}
	return &c, nil
}

// SessionSig 返回 Dashboard 会话（及 CSRF token）载荷的签名。
func (k *Keys) SessionSig(payload string) string {
	m := hmac.New(sha256.New, k.tokenKey)
	m.Write([]byte("session:" + payload))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// CAS 预签名 URL：/cas/<digest>?op=put|get&exp=<unix>&sig=<hmac>

// CAS 预签名 URL 的操作（CASURL、CheckCASSig 的 op）。
const (
	// CASOpPut 是上传（PUT）。
	CASOpPut = "put"
	// CASOpGet 是下载（GET、HEAD）。
	CASOpGet = "get"
)

// CASURL 返回 CAS 对象的预签名 URL（相对路径），ttl 后失效。op 为 CASOpPut 或 CASOpGet。
func (k *Keys) CASURL(op, digest string, ttl time.Duration) string {
	exp := time.Now().Add(ttl).Unix()
	return fmt.Sprintf("/cas/%s?op=%s&exp=%d&sig=%s", digest, op, exp, k.casSig(op, digest, exp))
}

func (k *Keys) casSig(op, digest string, exp int64) string {
	m := hmac.New(sha256.New, k.casKey)
	fmt.Fprintf(m, "%s\n%s\n%d", op, digest, exp)
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// CheckCASSig 校验预签名 URL 的签名和有效期。
func (k *Keys) CheckCASSig(op, digest, expStr, sig string) bool {
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(sig), []byte(k.casSig(op, digest, exp))) == 1
}

// ValidAdminToken 判断 tok 是否为 admin token（Dashboard 用 admin token 登录时使用）。
func (k *Keys) ValidAdminToken(tok string) bool {
	return tok != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(k.adminToken)) == 1
}

// CheckAdmin 校验 CLI 请求头中的 admin token。
func (k *Keys) CheckAdmin(h http.Header) error {
	tok, ok := strings.CutPrefix(h.Get("Authorization"), "Bearer ")
	if !ok || !k.ValidAdminToken(tok) {
		return errors.New("admin token 无效")
	}
	return nil
}
