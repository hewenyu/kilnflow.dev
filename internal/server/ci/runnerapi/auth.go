package runnerapi

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/rpcerr"
	"github.com/hewenyu/kilnflow.dev/internal/server/auth"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

const (
	AccessTokenTTL      = 15 * time.Minute
	AccessTokenAudience = "runner-api"
	authClockSkew       = time.Minute
	minNonceLen         = 16
	MaxNonceLen         = 128
	NonceRetention      = 10 * time.Minute
)

type Rejection struct{ msg string }

func (r *Rejection) Error() string { return r.msg }

func Reject(format string, args ...any) error { return &Rejection{msg: fmt.Sprintf(format, args...)} }

func IsRejection(err error) bool {
	_, ok := errors.AsType[*Rejection](err)
	return ok
}

var (
	ErrRevoked         = errors.New("runner 已被吊销或不存在")
	errUnauthenticated = errors.New("未认证")
)

func (s *Service) enrollCI(ctx context.Context, m *runnerv1.EnrollRequest) (runnerID int64, pool, kind string, err error) {
	if len(m.PublicKey) != ed25519.PublicKeySize {
		return 0, "", "", Reject("公钥无效")
	}
	if m.Name == "" {
		return 0, "", "", Reject("需要 Runner 名称")
	}
	err = s.db.Tx(ctx, func(tx pgx.Tx) error {
		var tid int64
		qerr := tx.QueryRow(ctx, `SELECT id, pool, kind FROM enrollment_tokens WHERE token_hash=$1 AND used_at IS NULL AND expires_at > now() FOR UPDATE`,
			auth.HashEnrollToken(m.Token)).Scan(&tid, &pool, &kind)
		if errors.Is(qerr, pgx.ErrNoRows) {
			return Reject("enroll token 无效、已使用或已过期")
		}
		if qerr != nil {
			return qerr
		}
		if kind != store.RunnerKindCI {
			return Reject("只支持 CI Runner 注册令牌")
		}
		var existingKind string
		qerr = tx.QueryRow(ctx, `SELECT kind FROM runners WHERE name=$1 FOR UPDATE`, m.Name).Scan(&existingKind)
		switch {
		case qerr == nil && existingKind != kind:
			return Reject("名称 %s 已被其他类型的 Runner 使用，不能用 CI Runner 令牌重新注册；请换一个名称", m.Name)
		case qerr != nil && !errors.Is(qerr, pgx.ErrNoRows):
			return qerr
		}
		qerr = tx.QueryRow(ctx, `INSERT INTO runners (name, kind, public_key, version, state, last_seen_at) VALUES ($1,$2,$3,$4,'active',now())
			ON CONFLICT (name) DO UPDATE SET public_key=EXCLUDED.public_key, version=EXCLUDED.version, state='active', drain=false, last_seen_at=now()
			  WHERE runners.kind=EXCLUDED.kind
			RETURNING id`, m.Name, kind, m.PublicKey, m.State.GetVersion()).Scan(&runnerID)
		if errors.Is(qerr, pgx.ErrNoRows) {
			return Reject("名称 %s 已被另一种 Runner 使用，不能用 CI Runner 令牌重新注册；请换一个名称", m.Name)
		}
		if qerr != nil {
			return qerr
		}
		caps := map[string]any{"host_fingerprint": m.State.GetHostFingerprint()}
		if _, qerr = tx.Exec(ctx, `INSERT INTO ci_runners (runner_id, pool, platforms, executors, capabilities) VALUES ($1,$2,$3,$4,$5)
			ON CONFLICT (runner_id) DO UPDATE SET pool=EXCLUDED.pool, platforms=EXCLUDED.platforms, executors=EXCLUDED.executors,
			  capabilities=EXCLUDED.capabilities, capacity=NULL, running_jobs=0`,
			runnerID, pool, orEmpty(m.State.GetPlatforms()), orEmpty(m.State.GetExecutors()), store.MustJSON(caps)); qerr != nil {
			return qerr
		}
		if _, qerr = tx.Exec(ctx, `UPDATE enrollment_tokens SET used_at=now(), runner_id=$2 WHERE id=$1`, tid, runnerID); qerr != nil {
			return qerr
		}
		return store.Audit(ctx, tx, "runner:"+m.Name, "runner.enroll", map[string]any{"runner_id": runnerID, "pool": pool, "kind": kind})
	})
	return runnerID, pool, kind, err
}

func (s *Service) authenticateRunner(ctx context.Context, runnerID, ts int64, nonce string, sig []byte) (string, time.Time, error) {
	if d := time.Since(time.Unix(ts, 0)); d > authClockSkew || d < -authClockSkew {
		return "", time.Time{}, Reject("时间戳与 Server 相差超过 %d 秒，请检查 Runner 的时钟", int64(authClockSkew/time.Second))
	}
	if len(nonce) < minNonceLen || len(nonce) > MaxNonceLen {
		return "", time.Time{}, Reject("随机数无效")
	}
	var pub []byte
	var state string
	err := s.db.QueryRow(ctx, `SELECT public_key, state FROM runners WHERE id=$1`, runnerID).Scan(&pub, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", time.Time{}, ErrRevoked
	}
	if err != nil {
		return "", time.Time{}, err
	}
	if state != store.RunnerActive {
		return "", time.Time{}, ErrRevoked
	}
	msg := fmt.Sprintf("kiln-runner-auth:%d:%d:%s", runnerID, ts, nonce)
	if !ed25519.Verify(pub, []byte(msg), sig) {
		return "", time.Time{}, Reject("签名无效")
	}
	tag, err := s.db.Exec(ctx, `INSERT INTO auth_nonces (runner_id, nonce) VALUES ($1,$2) ON CONFLICT DO NOTHING`, runnerID, nonce)
	if err != nil {
		return "", time.Time{}, err
	}
	if tag.RowsAffected() == 0 {
		return "", time.Time{}, Reject("随机数已使用过")
	}
	exp := time.Now().Add(AccessTokenTTL)
	return s.keys.SignToken(auth.Claims{Sub: runnerID, Exp: exp.Unix(), Aud: AccessTokenAudience}), exp, nil
}

func (s *Service) authorizeHeader(ctx context.Context, h http.Header) (int64, error) {
	tok, ok := strings.CutPrefix(h.Get("Authorization"), "Bearer ")
	if !ok {
		return 0, connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("%w：缺少 access token", errUnauthenticated))
	}
	c, err := s.keys.VerifyToken(tok, AccessTokenAudience)
	if err != nil {
		return 0, connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("%w：%w", errUnauthenticated, err))
	}
	var state, kind string
	err = s.db.QueryRow(ctx, `SELECT state, kind FROM runners WHERE id=$1`, c.Sub).Scan(&state, &kind)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && state != store.RunnerActive) {
		return 0, rpcerr.RunnerRevoked()
	}
	if err != nil {
		return 0, fmt.Errorf("读取 Runner 状态：%w", err)
	}
	if kind != store.RunnerKindCI {
		return 0, connect.NewError(connect.CodePermissionDenied, errors.New("这个接口只接受 CI Runner"))
	}
	return c.Sub, nil
}
