package cistore

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/randtoken"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

// AttemptTokenPrefix 是 attempt token 的前缀：托管执行的一次性 Runner 用它代替 access token（kiln-attempt-<attempt id>-<随机串>）。
const AttemptTokenPrefix = "kiln-attempt-"

const attemptTokenBytes = 32

// NewAttemptToken 生成 attempt 的 token 和保存在 attempts.token_hash 中的摘要。
func NewAttemptToken(attemptID int64) (token string, hash []byte) {
	token = AttemptTokenPrefix + strconv.FormatInt(attemptID, 10) + "-" + randtoken.New(attemptTokenBytes)
	sum := sha256.Sum256([]byte(token))
	return token, sum[:]
}

// AttemptOfToken 返回 token 对应的 attempt；格式不对、attempt 不存在或 token 已作废时 ok 为 false。
func AttemptOfToken(ctx context.Context, q store.Querier, token string) (attemptID int64, ok bool, err error) {
	id, ok := attemptIDOfToken(token)
	if !ok {
		return 0, false, nil
	}
	var hash []byte
	err = q.QueryRow(ctx, `SELECT token_hash FROM attempts WHERE id=$1`, id).Scan(&hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	sum := sha256.Sum256([]byte(token))
	if hash == nil || subtle.ConstantTimeCompare(hash, sum[:]) != 1 {
		return 0, false, nil
	}
	return id, true, nil
}

func attemptIDOfToken(token string) (int64, bool) {
	rest, found := strings.CutPrefix(token, AttemptTokenPrefix)
	idText, _, cut := strings.Cut(rest, "-")
	if !found || !cut {
		return 0, false
	}
	id, err := strconv.ParseInt(idText, 10, 64)
	return id, err == nil && id > 0
}

// RevokeAttemptToken 作废 attempt 的 token：之后用它的调用都被拒绝。
func RevokeAttemptToken(ctx context.Context, q store.Execer, attemptID int64) error {
	_, err := q.Exec(ctx, `UPDATE attempts SET token_hash=NULL WHERE id=$1`, attemptID)
	return err
}
