package cloudreview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/mcp"
	"github.com/hewenyu/kilnflow.dev/internal/randtoken"
	"github.com/hewenyu/kilnflow.dev/internal/secretbox"
)

const (
	deliveryMaxErrorLen = 1000
	deliveryBackoffBase = 2 * time.Second
	deliveryBackoffMax  = 5 * time.Minute
	maxSubTTLMs         = int64(30 * 24 * time.Hour / time.Millisecond)
	minSubTTLMs         = int64(5 * time.Minute / time.Millisecond)
	secretRotateWindow  = 15 * time.Minute
)

func eventAAD(subID, slot string) []byte {
	return secretbox.AAD("ai-mcp-sub-"+slot, 0, subID)
}

func (s *Service) ListEvents(context.Context) ([]mcp.EventDef, error) {
	return []mcp.EventDef{
		{
			Name:        EventReviewReady,
			Description: "Authorized queue has claimable review tasks. Call acquire_review next.",
			Delivery:    []string{"webhook"},
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"repo": map[string]any{"type": "string", "minLength": 1, "maxLength": 200},
				},
			},
			PayloadSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"acquire_ref", "queue_hint"},
				"properties": map[string]any{
					"acquire_ref": map[string]any{"type": "string", "minLength": 1},
					"queue_hint":  map[string]any{"type": "string"},
					"repo":        map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:        EventReviewCancelled,
			Description: "A specific attempt was cancelled or superseded. Call get_review_status before stopping any session.",
			Delivery:    []string{"webhook"},
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"repo": map[string]any{"type": "string", "minLength": 1, "maxLength": 200},
				},
			},
			PayloadSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"attempt_id", "epoch", "session_id", "reason"},
				"properties": map[string]any{
					"attempt_id": map[string]any{"type": "integer"},
					"epoch":      map[string]any{"type": "integer"},
					"session_id": map[string]any{"type": "string"},
					"reason":     map[string]any{"type": "string"},
					"repo":       map[string]any{"type": "string"},
				},
			},
		},
	}, nil
}

func (s *Service) Subscribe(ctx context.Context, req mcp.SubscribeRequest) (*mcp.SubscribeResponse, error) {
	p, err := principalFromContext(ctx)
	if err != nil {
		return nil, mcp.NewRPCError(mcp.CodeUnauthorized, err.Error(), nil)
	}
	if req.Name != EventReviewReady && req.Name != EventReviewCancelled {
		return nil, mcp.NewRPCError(mcp.CodeInvalidParams, "unknown event name: "+req.Name, nil)
	}
	if !slices.Contains(p.Scopes, ScopeReview) {
		return nil, mcp.NewRPCError(mcp.CodeForbidden, "principal lacks "+ScopeReview+" scope", nil)
	}
	argSchema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"repo": map[string]any{"type": "string", "minLength": 1, "maxLength": 200},
		},
	}
	if err := mcp.ValidateSchema(argSchema, req.Arguments); err != nil {
		return nil, mcp.NewRPCError(mcp.CodeInvalidParams, err.Error(), nil)
	}
	var args struct {
		Repo string `json:"repo"`
	}
	if err := json.Unmarshal(req.Arguments, &args); err != nil {
		return nil, mcp.NewRPCError(mcp.CodeInvalidParams, "invalid event arguments", nil)
	}
	if args.Repo != "" && !p.AllowsRepo(args.Repo) {
		return nil, mcp.NewRPCError(mcp.CodeForbidden, "principal is not authorized for repo "+args.Repo, nil)
	}
	canon, err := mcp.CanonicalJSON(map[string]any{})
	if args.Repo != "" {
		canon, err = mcp.CanonicalJSON(map[string]any{"repo": strings.ToLower(args.Repo)})
	}
	if err != nil {
		return nil, mcp.NewRPCError(mcp.CodeInvalidParams, "failed to canonicalize arguments", nil)
	}
	if _, err := mcp.ValidateCallbackURL(req.Delivery.URL); err != nil {
		return nil, mcp.CallbackError(mcp.ReasonCallbackInvalid, err.Error())
	}
	key, err := mcp.ParseWebhookSecret(req.Delivery.Secret)
	if err != nil {
		return nil, mcp.NewRPCError(mcp.CodeInvalidParams, err.Error(), nil)
	}
	subID := mcp.SubscriptionID(p.Subject, req.Delivery.URL, req.Name, canon)
	now := s.now()

	var cachedUntil time.Time
	err = s.db.QueryRow(ctx, `SELECT verified_until FROM ai_mcp_verified_callbacks WHERE principal_id=$1 AND callback_url=$2`,
		p.ID, req.Delivery.URL).Scan(&cachedUntil)
	if errors.Is(err, pgx.ErrNoRows) || !cachedUntil.After(now) {
		if verr := mcp.VerifyCallback(ctx, s.webhookClient, subID, req.Delivery.URL, key, now); verr != nil {
			return nil, verr
		}
		if _, err := s.db.Exec(ctx, `INSERT INTO ai_mcp_verified_callbacks (principal_id, callback_url, verified_until)
			VALUES ($1,$2,$3) ON CONFLICT (principal_id, callback_url) DO UPDATE SET verified_until=EXCLUDED.verified_until`,
			p.ID, req.Delivery.URL, now.Add(s.cfg.VerifyCacheTTL)); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}

	sealed, err := secretbox.Seal(s.cfg.MasterKey, eventAAD(subID, "cur"), key)
	if err != nil {
		return nil, err
	}
	refreshBefore := s.computeRefreshBefore(now, req.TTLMs)

	err = s.db.Tx(ctx, func(tx pgx.Tx) error {
		var pState string
		if err := tx.QueryRow(ctx, `SELECT state FROM ai_mcp_principals WHERE id=$1 FOR UPDATE`, p.ID).Scan(&pState); err != nil {
			return err
		}
		if pState != "active" {
			return mcp.NewRPCError(mcp.CodeUnauthorized, "principal revoked", nil)
		}
		var (
			oldCT, oldDEK         []byte
			oldPrevCT, oldPrevDEK []byte
			oldPrevUntil          *time.Time
			oldRefresh            *time.Time
			curState              string
		)
		err := tx.QueryRow(ctx, `SELECT secret_ciphertext, secret_wrapped_dek,
				prev_secret_ciphertext, prev_secret_wrapped_dek, prev_secret_until,
				refresh_before, state
			FROM ai_mcp_subscriptions WHERE id=$1 FOR UPDATE`, subID).
			Scan(&oldCT, &oldDEK, &oldPrevCT, &oldPrevDEK, &oldPrevUntil, &oldRefresh, &curState)
		if errors.Is(err, pgx.ErrNoRows) {
			_, err = tx.Exec(ctx, `INSERT INTO ai_mcp_subscriptions (
					id, principal_id, event_name, arguments, repo_filter, callback_url,
					secret_ciphertext, secret_wrapped_dek, refresh_before, state, created_at, updated_at
				) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,'active',$10,$10)`,
				subID, p.ID, req.Name, canon, strings.ToLower(args.Repo), req.Delivery.URL,
				sealed.Ciphertext, sealed.WrappedDEK, refreshBefore, now)
			return err
		}
		if err != nil {
			return err
		}
		var prevCT, prevDEK []byte
		var prevUntil *time.Time
		wasLive := curState == "active" && (oldRefresh == nil || oldRefresh.After(now))
		if !wasLive {
			if _, err := tx.Exec(ctx, `UPDATE ai_cloud_acquire_refs SET invalidated=true
				WHERE principal_id=$1 AND subscription_id=$2 AND attempt_id IS NULL`, p.ID, subID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE ai_mcp_deliveries SET state='dead', last_error='subscription_expired_or_reset', updated_at=$2
				WHERE subscription_id=$1 AND state='pending'`, subID, now); err != nil {
				return err
			}
		} else {
			prevCT, prevDEK, prevUntil = s.rotatePrevSecret(subID, key, oldCT, oldDEK, oldPrevCT, oldPrevDEK, oldPrevUntil, now)
		}
		_, err = tx.Exec(ctx, `UPDATE ai_mcp_subscriptions
			SET secret_ciphertext=$2, secret_wrapped_dek=$3,
			    prev_secret_ciphertext=$4,
			    prev_secret_wrapped_dek=$5,
			    prev_secret_until=$6,
			    refresh_before=$7, state='active', renewal_alerted_at=NULL, updated_at=$8
			WHERE id=$1`,
			subID, sealed.Ciphertext, sealed.WrappedDEK, prevCT, prevDEK, prevUntil, refreshBefore, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	var rb *string
	if refreshBefore != nil {
		v := refreshBefore.UTC().Format(time.RFC3339)
		rb = &v
	}
	return &mcp.SubscribeResponse{
		ID:            subID,
		RefreshBefore: rb,
		Cursor:        nil,
		Truncated:     false,
	}, nil
}

func (s *Service) rotatePrevSecret(subID string, key, oldCT, oldDEK, oldPrevCT, oldPrevDEK []byte, oldPrevUntil *time.Time, now time.Time) (prevCT, prevDEK []byte, prevUntil *time.Time) {
	if len(oldCT) > 0 && len(oldDEK) > 0 {
		oldKey, oerr := secretbox.Open(s.cfg.MasterKey, eventAAD(subID, "cur"), secretbox.Sealed{Ciphertext: oldCT, WrappedDEK: oldDEK})
		if oerr == nil && string(oldKey) != string(key) {
			if prevSealed, serr := secretbox.Seal(s.cfg.MasterKey, eventAAD(subID, "prev"), oldKey); serr == nil {
				t := now.Add(secretRotateWindow)
				return prevSealed.Ciphertext, prevSealed.WrappedDEK, &t
			}
		}
	}
	if oldPrevUntil != nil && oldPrevUntil.After(now) && len(oldPrevCT) > 0 && len(oldPrevDEK) > 0 {
		return oldPrevCT, oldPrevDEK, oldPrevUntil
	}
	return nil, nil, nil
}

func (s *Service) computeRefreshBefore(now time.Time, ttlMs *int64) *time.Time {
	dur := s.cfg.SubscriptionTTL
	if ttlMs != nil {
		ms := min(max(*ttlMs, minSubTTLMs), maxSubTTLMs)
		dur = time.Duration(ms) * time.Millisecond
	}
	t := now.Add(dur)
	return &t
}

func (s *Service) Unsubscribe(ctx context.Context, req mcp.UnsubscribeRequest) error {
	p, err := principalFromContext(ctx)
	if err != nil {
		return mcp.NewRPCError(mcp.CodeUnauthorized, err.Error(), nil)
	}
	var args struct {
		Repo string `json:"repo"`
	}
	if err := json.Unmarshal(req.Arguments, &args); err != nil {
		return mcp.NewRPCError(mcp.CodeInvalidParams, "invalid event arguments", nil)
	}
	canon, err := mcp.CanonicalJSON(map[string]any{})
	if args.Repo != "" {
		canon, err = mcp.CanonicalJSON(map[string]any{"repo": strings.ToLower(args.Repo)})
	}
	if err != nil {
		return err
	}
	subID := mcp.SubscriptionID(p.Subject, req.Delivery.URL, req.Name, canon)
	now := s.now()
	return s.db.Tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE ai_mcp_subscriptions SET state='unsubscribed', updated_at=$3
			WHERE id=$1 AND principal_id=$2`, subID, p.ID, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE ai_mcp_deliveries SET state='dead', last_error='unsubscribed', updated_at=$2
			WHERE subscription_id=$1 AND state='pending'`, subID, now); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE ai_cloud_acquire_refs SET invalidated=true
			WHERE principal_id=$1 AND subscription_id=$2 AND attempt_id IS NULL`, p.ID, subID)
		return err
	})
}

func (s *Service) enqueueReadyTx(ctx context.Context, tx pgx.Tx, repoName string, now time.Time) error {
	rows, err := tx.Query(ctx, `SELECT s.id, s.principal_id, s.repo_filter, p.allowed_repos
		FROM ai_mcp_subscriptions s
		JOIN ai_mcp_principals p ON p.id=s.principal_id
		WHERE s.event_name='review.ready' AND s.state='active' AND p.state='active'
		  AND (s.refresh_before IS NULL OR s.refresh_before > $1)`, now)
	if err != nil {
		return err
	}
	type subRow struct {
		id           string
		principalID  int64
		repoFilter   string
		allowedRepos []string
	}
	subs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (subRow, error) {
		var item subRow
		err := r.Scan(&item.id, &item.principalID, &item.repoFilter, &item.allowedRepos)
		return item, err
	})
	if err != nil {
		return err
	}
	repoLower := strings.ToLower(repoName)
	for _, sub := range subs {
		if !allowsRepoList(sub.allowedRepos, repoLower) {
			continue
		}
		if sub.repoFilter != "" && sub.repoFilter != repoLower {
			continue
		}
		eventID := "evt_rdy_" + randtoken.New(12)
		coalesceKey := "ready:" + sub.id
		acquireRef := "wake_" + randtoken.New(16)
		data := map[string]any{"acquire_ref": acquireRef, "queue_hint": "ready"}
		if sub.repoFilter != "" {
			data["repo"] = sub.repoFilter
		}
		payload := mustJSON(map[string]any{
			"eventId":   eventID,
			"name":      EventReviewReady,
			"version":   ProtocolVersion,
			"timestamp": now.UTC().Format(time.RFC3339),
			"data":      data,
			"cursor":    nil,
		})
		var persistedPayload []byte
		if err := tx.QueryRow(ctx, `INSERT INTO ai_mcp_deliveries (
				event_id, subscription_id, event_name, coalesce_key, occurred_at, payload, state, next_attempt_at, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,'pending',$5,$5)
			ON CONFLICT (coalesce_key) WHERE state = 'pending' AND attempts = 0 AND coalesce_key IS NOT NULL
			DO UPDATE SET occurred_at=EXCLUDED.occurred_at, updated_at=EXCLUDED.updated_at
			RETURNING payload`,
			eventID, sub.id, EventReviewReady, coalesceKey, now, payload).Scan(&persistedPayload); err != nil {
			return err
		}
		var envelope struct {
			Data struct {
				AcquireRef string `json:"acquire_ref"`
			} `json:"data"`
		}
		persistedRef := acquireRef
		if json.Unmarshal(persistedPayload, &envelope) == nil && envelope.Data.AcquireRef != "" {
			persistedRef = envelope.Data.AcquireRef
		}
		if _, err := tx.Exec(ctx, `INSERT INTO ai_cloud_acquire_refs (principal_id, acquire_ref, attempt_id, subscription_id, repo_filter, created_at)
			VALUES ($1,$2,NULL,$3,$4,$5)
			ON CONFLICT (principal_id, acquire_ref) DO NOTHING`,
			sub.principalID, persistedRef, sub.id, sub.repoFilter, now); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) enqueueCancelledTx(ctx context.Context, tx pgx.Tx, repoName string, attemptID, epoch int64, sessionID, reason string, now time.Time) error {
	rows, err := tx.Query(ctx, `SELECT s.id, s.repo_filter, p.allowed_repos
		FROM ai_mcp_subscriptions s
		JOIN ai_mcp_principals p ON p.id=s.principal_id
		WHERE s.event_name='review.cancelled' AND s.state='active' AND p.state='active'
		  AND (s.refresh_before IS NULL OR s.refresh_before > $1)`, now)
	if err != nil {
		return err
	}
	type subRow struct {
		id           string
		repoFilter   string
		allowedRepos []string
	}
	subs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (subRow, error) {
		var item subRow
		err := r.Scan(&item.id, &item.repoFilter, &item.allowedRepos)
		return item, err
	})
	if err != nil {
		return err
	}
	repoLower := strings.ToLower(repoName)
	for _, sub := range subs {
		if !allowsRepoList(sub.allowedRepos, repoLower) {
			continue
		}
		if sub.repoFilter != "" && sub.repoFilter != repoLower {
			continue
		}
		eventID := "evt_can_" + randtoken.New(12)
		data := map[string]any{
			"attempt_id": attemptID,
			"epoch":      epoch,
			"session_id": sessionID,
			"reason":     reason,
		}
		if sub.repoFilter != "" {
			data["repo"] = sub.repoFilter
		}
		payload := mustJSON(map[string]any{
			"eventId":   eventID,
			"name":      EventReviewCancelled,
			"version":   ProtocolVersion,
			"timestamp": now.UTC().Format(time.RFC3339),
			"data":      data,
			"cursor":    nil,
		})
		if _, err := tx.Exec(ctx, `INSERT INTO ai_mcp_deliveries (
				event_id, subscription_id, event_name, coalesce_key, occurred_at, payload, state, next_attempt_at, updated_at
			) VALUES ($1,$2,$3,NULL,$4,$5,'pending',$4,$4)`,
			eventID, sub.id, EventReviewCancelled, now, payload); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) DeliverDue(ctx context.Context) (int, error) {
	now := s.now()
	type pending struct {
		id        int64
		eventID   string
		subID     string
		payload   []byte
		attempts  int
		callback  string
		subState  string
		pState    string
		refresh   *time.Time
		curCT     []byte
		curDEK    []byte
		prevCT    []byte
		prevDEK   []byte
		prevUntil *time.Time
	}
	rows, err := s.db.Query(ctx, `SELECT d.id, d.event_id, d.subscription_id, d.payload, d.attempts,
			s.callback_url, s.state, p.state, s.refresh_before,
			s.secret_ciphertext, s.secret_wrapped_dek,
			s.prev_secret_ciphertext, s.prev_secret_wrapped_dek, s.prev_secret_until
		FROM ai_mcp_deliveries d
		JOIN ai_mcp_subscriptions s ON s.id=d.subscription_id
		JOIN ai_mcp_principals p ON p.id=s.principal_id
		WHERE d.state='pending' AND d.next_attempt_at <= $1
		ORDER BY d.id LIMIT $2`, now, DefaultDeliveryBatch)
	if err != nil {
		return 0, err
	}
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pending, error) {
		var it pending
		err := r.Scan(&it.id, &it.eventID, &it.subID, &it.payload, &it.attempts,
			&it.callback, &it.subState, &it.pState, &it.refresh,
			&it.curCT, &it.curDEK, &it.prevCT, &it.prevDEK, &it.prevUntil)
		return it, err
	})
	if err != nil {
		return 0, err
	}
	for _, it := range items {
		if it.subState != "active" || it.pState != "active" || (it.refresh != nil && !it.refresh.After(now)) {
			_, _ = s.db.Exec(ctx, `UPDATE ai_mcp_deliveries SET state='dead', last_error='subscription_inactive', updated_at=$2 WHERE id=$1`, it.id, now)
			continue
		}
		curKey, err := secretbox.Open(s.cfg.MasterKey, eventAAD(it.subID, "cur"), secretbox.Sealed{Ciphertext: it.curCT, WrappedDEK: it.curDEK})
		if err != nil {
			_, _ = s.db.Exec(ctx, `UPDATE ai_mcp_deliveries SET state='dead', last_error='secret_decrypt_failed', updated_at=$2 WHERE id=$1`, it.id, now)
			continue
		}
		keys := [][]byte{curKey}
		if len(it.prevCT) > 0 && len(it.prevDEK) > 0 && it.prevUntil != nil && it.prevUntil.After(now) {
			if prevKey, perr := secretbox.Open(s.cfg.MasterKey, eventAAD(it.subID, "prev"), secretbox.Sealed{Ciphertext: it.prevCT, WrappedDEK: it.prevDEK}); perr == nil {
				keys = append(keys, prevKey)
			}
		}
		if _, err := s.db.Exec(ctx, `UPDATE ai_mcp_deliveries SET attempts=attempts+1, updated_at=$2 WHERE id=$1`, it.id, now); err != nil {
			continue
		}
		tries := it.attempts + 1
		res, sendErr := mcp.SendWebhook(ctx, s.webhookClient, mcp.WebhookDelivery{
			SubscriptionID: it.subID,
			URL:            it.callback,
			EventID:        it.eventID,
			Keys:           keys,
			Body:           it.payload,
			Now:            now,
		})
		if sendErr == nil && res.Accepted {
			_, _ = s.db.Exec(ctx, `UPDATE ai_mcp_deliveries SET state='done', last_status=$2, last_error='', delivered_at=$3, updated_at=$3 WHERE id=$1`,
				it.id, res.Status, now)
			continue
		}
		errMsg := ""
		if sendErr != nil {
			errMsg = mcp.ScrubSecretText(sendErr.Error())
		} else {
			errMsg = fmt.Sprintf("HTTP %d", res.Status)
		}
		if len(errMsg) > deliveryMaxErrorLen {
			errMsg = errMsg[:deliveryMaxErrorLen]
		}
		if res.Status == http.StatusGone || res.Status == http.StatusRequestEntityTooLarge || tries >= DefaultMaxDeliverTries {
			_, _ = s.db.Exec(ctx, `UPDATE ai_mcp_deliveries SET state='dead', last_status=$2, last_error=$3, updated_at=$4 WHERE id=$1`,
				it.id, res.Status, errMsg, now)
			if res.Status == http.StatusGone {
				_, _ = s.db.Exec(ctx, `UPDATE ai_mcp_subscriptions SET state='unsubscribed', updated_at=$2 WHERE id=$1`, it.subID, now)
				_, _ = s.db.Exec(ctx, `UPDATE ai_cloud_acquire_refs SET invalidated=true WHERE subscription_id=$1 AND attempt_id IS NULL`, it.subID)
			}
			s.log.Warn("cloudreview mcp event delivery dead", "event_id", it.eventID, "sub", it.subID, "status", res.Status, "attempts", tries, "err", errMsg)
			continue
		}
		backoff := min(deliveryBackoffBase*time.Duration(1<<min(tries-1, 8)), deliveryBackoffMax)
		_, _ = s.db.Exec(ctx, `UPDATE ai_mcp_deliveries SET last_status=$2, last_error=$3, next_attempt_at=$4, updated_at=$5 WHERE id=$1`,
			it.id, res.Status, errMsg, now.Add(backoff), now)
	}
	return len(items), nil
}

func (s *Service) ExpireAndAlertSubscriptions(ctx context.Context) error {
	now := s.now()
	if _, err := s.db.Exec(ctx, `UPDATE ai_mcp_subscriptions SET state='expired', updated_at=$1
		WHERE state='active' AND refresh_before IS NOT NULL AND refresh_before <= $1`, now); err != nil {
		return err
	}
	if _, err := s.db.Exec(ctx, `UPDATE ai_cloud_acquire_refs r SET invalidated=true
		FROM ai_mcp_subscriptions s
		WHERE r.subscription_id=s.id AND r.attempt_id IS NULL AND NOT r.invalidated AND s.state <> 'active'`); err != nil {
		return err
	}
	if _, err := s.db.Exec(ctx, `UPDATE ai_mcp_deliveries d SET state='dead', last_error='subscription_inactive', updated_at=$1
		FROM ai_mcp_subscriptions s
		WHERE d.subscription_id=s.id AND d.state='pending' AND s.state <> 'active'`, now); err != nil {
		return err
	}
	rows, err := s.db.Query(ctx, `UPDATE ai_mcp_subscriptions
		SET renewal_alerted_at=$1, updated_at=$1
		WHERE state='active' AND refresh_before IS NOT NULL
		  AND refresh_before <= $2 AND renewal_alerted_at IS NULL
		RETURNING id`, now, now.Add(s.cfg.RenewalLead))
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, id := range ids {
		s.log.Warn("cloudreview mcp subscription renewal due", "sub", id)
	}
	return nil
}

func (s *Service) RenotifyStarvedQueues(ctx context.Context) error {
	now := s.now()
	cutoff := now.Add(-s.cfg.RenotifyInterval)
	return s.db.Tx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT DISTINCT t.repo_id, t.repo_name
			FROM ai_cloud_tasks t
			WHERE t.state='ready'
			  AND (t.last_notified_at IS NULL OR t.last_notified_at <= $1)
			  AND (SELECT count(*) FROM ai_cloud_tasks r WHERE r.repo_id=t.repo_id AND r.state='running') < t.max_concurrency`, cutoff)
		if err != nil {
			return err
		}
		type repoRow struct {
			id   int64
			name string
		}
		repos, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (repoRow, error) {
			var rr repoRow
			err := r.Scan(&rr.id, &rr.name)
			return rr, err
		})
		if err != nil {
			return err
		}
		for _, r := range repos {
			if err := s.enqueueReadyTx(ctx, tx, r.name, now); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE ai_cloud_tasks SET last_notified_at=$2, updated_at=$2
				WHERE repo_id=$1 AND state='ready'`, r.id, now); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Service) SweepOnce(ctx context.Context) error {
	if err := s.EvaluatePending(ctx); err != nil {
		return err
	}
	if err := s.sweepBindTimeouts(ctx); err != nil {
		return err
	}
	if err := s.sweepExecutionDeadlines(ctx); err != nil {
		return err
	}
	if err := s.ExpireAndAlertSubscriptions(ctx); err != nil {
		return err
	}
	if err := s.RenotifyStarvedQueues(ctx); err != nil {
		return err
	}
	_, err := s.DeliverDue(ctx)
	return err
}

const sweepBatchSize = 100

func (s *Service) sweepBindTimeouts(ctx context.Context) error {
	now := s.now()
	type pair struct{ attemptID, taskID int64 }
	for ctx.Err() == nil {
		rows, err := s.db.Query(ctx, `SELECT a.id, a.task_id FROM ai_cloud_attempts a
			JOIN ai_cloud_tasks t ON t.id=a.task_id AND t.current_attempt_id=a.id
			WHERE a.phase='starting' AND a.bind_deadline <= $1
			ORDER BY a.id LIMIT $2`, now, sweepBatchSize)
		if err != nil {
			return err
		}
		pairs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pair, error) {
			var p pair
			err := r.Scan(&p.attemptID, &p.taskID)
			return p, err
		})
		if err != nil {
			return err
		}
		for _, p := range pairs {
			if err := s.db.Tx(ctx, func(tx pgx.Tx) error {
				var (
					repoName    string
					state       string
					curAtt      *int64
					epoch       int64
					lostCount   int
					lostRetries int
					readyGen    int
					cancelReq   bool
				)
				err := tx.QueryRow(ctx, `SELECT repo_name, state, current_attempt_id, epoch, lost_count, lost_retries, ready_gen, cancel_requested
					FROM ai_cloud_tasks WHERE id=$1 FOR UPDATE`, p.taskID).
					Scan(&repoName, &state, &curAtt, &epoch, &lostCount, &lostRetries, &readyGen, &cancelReq)
				if err != nil || state != TaskRunning || curAtt == nil || *curAtt != p.attemptID {
					return err
				}
				tag, err := tx.Exec(ctx, `UPDATE ai_cloud_attempts
					SET phase='failed', launch_granted=false, failure_stage='bind', failure_code='infra.bind_timeout',
					    failure_message='session bind deadline expired; stale launch isolated', quota_leak_warned=true, finished_at=$2
					WHERE id=$1 AND phase='starting' AND bind_deadline <= $2`, p.attemptID, now)
				if err != nil || tag.RowsAffected() == 0 {
					return err
				}
				var sessionID string
				_ = tx.QueryRow(ctx, `SELECT coalesce(session_id, '') FROM ai_cloud_attempts WHERE id=$1`, p.attemptID).Scan(&sessionID)
				s.log.Warn("cloudreview bind timeout isolated; stale cloud session may still consume quota",
					"task", p.taskID, "attempt", p.attemptID, "epoch", epoch)
				if err := s.enqueueCancelledTx(ctx, tx, repoName, p.attemptID, epoch, sessionID, "bind_timeout", now); err != nil {
					return err
				}
				if !cancelReq && lostCount < lostRetries {
					nextLost := lostCount + 1
					if _, err := tx.Exec(ctx, `UPDATE ai_cloud_tasks
						SET state='ready', state_reason=$2, lost_count=$3, ready_gen=$4, ready_at=$5, last_notified_at=$5, updated_at=$5
						WHERE id=$1`,
						p.taskID, fmt.Sprintf("bind_timeout_requeued:%d/%d", nextLost, lostRetries), nextLost, readyGen+1, now); err != nil {
						return err
					}
					return s.enqueueReadyTx(ctx, tx, repoName, now)
				}
				if _, err := tx.Exec(ctx, `UPDATE ai_cloud_tasks
					SET state='failed', state_reason='bind_timeout_exhausted', finished_at=$2, updated_at=$2
					WHERE id=$1`, p.taskID, now); err != nil {
					return err
				}
				return s.notifyIfNextReadyTx(ctx, tx, now)
			}); err != nil {
				s.log.Warn("cloudreview sweep bind timeout failed", "task", p.taskID, "err", err)
			}
		}
		if len(pairs) < sweepBatchSize {
			return nil
		}
	}
	return nil
}

func (s *Service) sweepExecutionDeadlines(ctx context.Context) error {
	now := s.now()
	type pair struct{ attemptID, taskID int64 }
	for ctx.Err() == nil {
		rows, err := s.db.Query(ctx, `SELECT a.id, a.task_id FROM ai_cloud_attempts a
			JOIN ai_cloud_tasks t ON t.id=a.task_id AND t.current_attempt_id=a.id
			WHERE a.phase='running' AND a.grace_deadline IS NOT NULL AND a.grace_deadline <= $1
			ORDER BY a.id LIMIT $2`, now, sweepBatchSize)
		if err != nil {
			return err
		}
		pairs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pair, error) {
			var p pair
			err := r.Scan(&p.attemptID, &p.taskID)
			return p, err
		})
		if err != nil {
			return err
		}
		for _, p := range pairs {
			if err := s.db.Tx(ctx, func(tx pgx.Tx) error {
				var (
					repoName string
					state    string
					curAtt   *int64
					epoch    int64
				)
				err := tx.QueryRow(ctx, `SELECT repo_name, state, current_attempt_id, epoch FROM ai_cloud_tasks WHERE id=$1 FOR UPDATE`, p.taskID).
					Scan(&repoName, &state, &curAtt, &epoch)
				if err != nil || state != TaskRunning || curAtt == nil || *curAtt != p.attemptID {
					return err
				}
				var sessionID string
				tag, err := tx.Exec(ctx, `UPDATE ai_cloud_attempts
					SET phase='timed_out', launch_granted=false, failure_stage='timeout', failure_code='execution_timeout',
					    failure_message='execution and result grace deadline expired', finished_at=$2
					WHERE id=$1 AND phase='running' AND grace_deadline <= $2`, p.attemptID, now)
				if err != nil || tag.RowsAffected() == 0 {
					return err
				}
				_ = tx.QueryRow(ctx, `SELECT coalesce(session_id, '') FROM ai_cloud_attempts WHERE id=$1`, p.attemptID).Scan(&sessionID)
				if _, err := tx.Exec(ctx, `UPDATE ai_cloud_tasks
					SET state='timed_out', state_reason='execution_timeout', finished_at=$2, updated_at=$2
					WHERE id=$1`, p.taskID, now); err != nil {
					return err
				}
				if err := s.enqueueCancelledTx(ctx, tx, repoName, p.attemptID, epoch, sessionID, "execution_timeout", now); err != nil {
					return err
				}
				return s.notifyIfNextReadyTx(ctx, tx, now)
			}); err != nil {
				s.log.Warn("cloudreview sweep timeout failed", "task", p.taskID, "err", err)
			}
		}
		if len(pairs) < sweepBatchSize {
			return nil
		}
	}
	return nil
}

func (s *Service) notifyIfNextReadyTx(ctx context.Context, tx pgx.Tx, now time.Time) error {
	rows, err := tx.Query(ctx, `SELECT DISTINCT repo_name FROM ai_cloud_tasks t
		WHERE t.state='ready'
		  AND (SELECT count(*) FROM ai_cloud_tasks r WHERE r.repo_id=t.repo_id AND r.state='running') < t.max_concurrency`)
	if err != nil {
		return err
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := s.enqueueReadyTx(ctx, tx, name, now); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) Run(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.SweepInterval)
	defer ticker.Stop()
	for {
		if err := s.SweepOnce(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("cloudreview sweep error", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
