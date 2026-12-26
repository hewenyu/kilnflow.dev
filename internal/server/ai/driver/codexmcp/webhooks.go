package codexmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/mcp"
	"github.com/hewenyu/kilnflow.dev/internal/randtoken"
	"github.com/hewenyu/kilnflow.dev/internal/secretbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/ai"
)

const (
	maxActiveSubscriptions = 64
	maxWebhookFailures     = 10
	webhookSubscribeLock   = int64(0x6b696c6e_77687375)
)

var webhookRepoSchema = map[string]any{
	"type":                 "object",
	"additionalProperties": false,
	"properties": map[string]any{
		"repo": map[string]any{"type": "string", "maxLength": 200},
	},
}

type webhookOutboxPayload struct {
	SubscriptionID string `json:"subscription_id"`
	EventID        string `json:"event_id"`
	EventName      string `json:"event_name"`
	Body           []byte `json:"body"`
}

func (d *Driver) ListEvents(context.Context) ([]mcp.EventDef, error) {
	return []mcp.EventDef{
		{
			Name:        EventReviewReady,
			Description: "当有云端 AI 审计任务就绪时触发。",
			Delivery:    []string{"webhook"},
			InputSchema: webhookRepoSchema,
		},
		{
			Name:        EventReviewCancelled,
			Description: "当云端 AI 审计任务被取消时触发。",
			Delivery:    []string{"webhook"},
			InputSchema: webhookRepoSchema,
		},
	}, nil
}

func (d *Driver) Subscribe(ctx context.Context, req mcp.SubscribeRequest) (*mcp.SubscribeResponse, error) {
	if req.Name != EventReviewReady && req.Name != EventReviewCancelled {
		return nil, mcp.NewRPCError(mcp.CodeInvalidParams, "unsupported event: "+req.Name, nil)
	}
	if _, err := mcp.ValidateCallbackURL(req.Delivery.URL, d.cfg.AllowLoopback); err != nil {
		return nil, mcp.NewRPCError(mcp.CodeInvalidParams, err.Error(), nil)
	}
	secret, err := mcp.ParseWebhookSecret(req.Delivery.Secret)
	if err != nil {
		return nil, mcp.NewRPCError(mcp.CodeInvalidParams, err.Error(), nil)
	}
	var args struct {
		Repo string `json:"repo"`
	}
	if len(req.Arguments) > 0 {
		if err := mcp.ValidateSchema(webhookRepoSchema, req.Arguments); err != nil {
			return nil, mcp.NewRPCError(mcp.CodeInvalidParams, "invalid event arguments: "+err.Error(), nil)
		}
		if err := json.Unmarshal(req.Arguments, &args); err != nil {
			return nil, mcp.NewRPCError(mcp.CodeInvalidParams, "invalid event arguments", nil)
		}
	}
	repoFilter := strings.ToLower(strings.TrimSpace(args.Repo))
	now := d.now()
	var subID string
	err = d.db.Tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, webhookSubscribeLock); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `SELECT id FROM ai_cloud_subscriptions
			WHERE event_name=$1 AND repo_filter=$2 AND callback_url=$3 AND state='active'
			ORDER BY updated_at DESC LIMIT 1 FOR UPDATE`,
			req.Name, repoFilter, req.Delivery.URL).Scan(&subID)
		if err == nil {
			sealed, serr := secretbox.Seal(d.cfg.MasterKey, []byte("ai_sub:"+subID), secret)
			if serr != nil {
				return fmt.Errorf("加密回调密钥失败：%w", serr)
			}
			_, serr = tx.Exec(ctx, `UPDATE ai_cloud_subscriptions
				SET arguments=$2, secret_ciphertext=$3, secret_wrapped_dek=$4, failure_count=0, updated_at=$5
				WHERE id=$1`, subID, req.Arguments, sealed.Ciphertext, sealed.WrappedDEK, now)
			return serr
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var count int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM ai_cloud_subscriptions WHERE state='active'`).Scan(&count); err != nil {
			return err
		}
		if count >= maxActiveSubscriptions {
			return mcp.NewRPCError(mcp.CodeInvalidParams, "too many active subscriptions", nil)
		}
		subID = "sub_" + randtoken.New(12)
		sealed, serr := secretbox.Seal(d.cfg.MasterKey, []byte("ai_sub:"+subID), secret)
		if serr != nil {
			return fmt.Errorf("加密回调密钥失败：%w", serr)
		}
		_, serr = tx.Exec(ctx, `INSERT INTO ai_cloud_subscriptions (
			id, event_name, repo_filter, arguments, callback_url, secret_ciphertext, secret_wrapped_dek, state, failure_count, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,'active',0,$8,$8)`,
			subID, req.Name, repoFilter, req.Arguments, req.Delivery.URL,
			sealed.Ciphertext, sealed.WrappedDEK, now)
		return serr
	})
	if err != nil {
		return nil, err
	}
	return &mcp.SubscribeResponse{ID: subID}, nil
}

func (d *Driver) Unsubscribe(ctx context.Context, req mcp.UnsubscribeRequest) error {
	var args struct {
		Repo string `json:"repo"`
	}
	if len(req.Arguments) > 0 {
		if err := json.Unmarshal(req.Arguments, &args); err != nil {
			return mcp.NewRPCError(mcp.CodeInvalidParams, "invalid event arguments", nil)
		}
	}
	repoFilter := strings.ToLower(strings.TrimSpace(args.Repo))
	_, err := d.db.Exec(ctx, `UPDATE ai_cloud_subscriptions SET state='unsubscribed', updated_at=$3
		WHERE event_name=$1 AND callback_url=$2 AND state='active' AND ($4='' OR repo_filter=$4)`,
		req.Name, req.Delivery.URL, d.now(), repoFilter)
	return err
}

func (d *Driver) NotifyReady(ctx context.Context, tx pgx.Tx, sig ai.RunSignal) error {
	return d.enqueueEventTx(ctx, tx, EventReviewReady, sig)
}

func (d *Driver) NotifyCancelled(ctx context.Context, tx pgx.Tx, sig ai.RunSignal) error {
	return d.enqueueEventTx(ctx, tx, EventReviewCancelled, sig)
}

func (d *Driver) enqueueEventTx(ctx context.Context, tx pgx.Tx, eventName string, sig ai.RunSignal) error {
	if d.outbox == nil {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT id, repo_filter FROM ai_cloud_subscriptions WHERE event_name=$1 AND state='active'`, eventName)
	if err != nil {
		return err
	}
	type subRow struct {
		id         string
		repoFilter string
	}
	var subs []subRow
	for rows.Next() {
		var sr subRow
		if err := rows.Scan(&sr.id, &sr.repoFilter); err != nil {
			rows.Close()
			return err
		}
		subs = append(subs, sr)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	body, err := json.Marshal(map[string]any{
		"event":     eventName,
		"run_id":    sig.RunID,
		"epoch":     sig.Epoch,
		"repo":      sig.RepoName,
		"pr_number": sig.PRNumber,
		"head_sha":  sig.HeadSHA,
		"base_sha":  sig.BaseSHA,
		"provider":  sig.Provider,
		"model":     sig.Model,
		"reason":    sig.Reason,
	})
	if err != nil {
		return err
	}
	repoLower := strings.ToLower(sig.RepoName)
	for _, sr := range subs {
		if sr.repoFilter != "" && sr.repoFilter != "*" && sr.repoFilter != repoLower {
			continue
		}
		evID := fmt.Sprintf("evt_%s_%d_%d", eventName, sig.RunID, sig.Epoch)
		dedupe := fmt.Sprintf("ai-wh:%s:%s", sr.id, evID)
		if err := d.outbox.Enqueue(ctx, tx, dedupe, KindWebhook, webhookOutboxPayload{
			SubscriptionID: sr.id,
			EventID:        evID,
			EventName:      eventName,
			Body:           body,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (d *Driver) HandleWebhookOutbox(ctx context.Context, payload []byte) error {
	var p webhookOutboxPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return fmt.Errorf("解析 ai.mcp_webhook payload：%w", err)
	}
	var (
		callbackURL string
		ciphertext  []byte
		wrappedDEK  []byte
		state       string
	)
	if err := d.db.QueryRow(ctx, `SELECT callback_url, secret_ciphertext, secret_wrapped_dek, state
		FROM ai_cloud_subscriptions WHERE id=$1`, p.SubscriptionID).
		Scan(&callbackURL, &ciphertext, &wrappedDEK, &state); err != nil {
		return err
	}
	if state != "active" {
		return nil
	}
	key, err := secretbox.Open(d.cfg.MasterKey, []byte("ai_sub:"+p.SubscriptionID), secretbox.Sealed{
		Ciphertext: ciphertext,
		WrappedDEK: wrappedDEK,
	})
	if err != nil {
		return fmt.Errorf("解密回调密钥失败：%w", err)
	}
	res, err := mcp.SendWebhook(ctx, d.http, mcp.WebhookDelivery{
		SubscriptionID: p.SubscriptionID,
		URL:            callbackURL,
		EventID:        p.EventID,
		Key:            key,
		Body:           p.Body,
		Now:            d.now(),
		AllowLoopback:  d.cfg.AllowLoopback,
	})
	if err != nil {
		revoked := d.recordWebhookFailure(ctx, p.SubscriptionID, err.Error())
		if revoked {
			return nil
		}
		return err
	}
	if !res.Accepted {
		deliveryErr := fmt.Errorf("回调返回 HTTP %d", res.Status)
		revoked := d.recordWebhookFailure(ctx, p.SubscriptionID, deliveryErr.Error())
		if revoked {
			return nil
		}
		return deliveryErr
	}
	_, _ = d.db.Exec(ctx, `UPDATE ai_cloud_subscriptions SET failure_count=0, updated_at=$2 WHERE id=$1 AND failure_count>0`, p.SubscriptionID, d.now())
	return nil
}

func (d *Driver) recordWebhookFailure(ctx context.Context, subID, reason string) bool {
	var (
		count int
		state string
	)
	err := d.db.QueryRow(ctx, `UPDATE ai_cloud_subscriptions
		SET failure_count = failure_count + 1,
		    state = CASE WHEN failure_count + 1 >= $2 THEN 'revoked' ELSE state END,
		    updated_at = $3
		WHERE id = $1 AND state = 'active'
		RETURNING failure_count, state`, subID, maxWebhookFailures, d.now()).Scan(&count, &state)
	if err != nil {
		d.log.Warn("记录 MCP Webhook 失败次数出错", "sub", subID, "err", err)
		return false
	}
	if state == "revoked" {
		d.log.Warn("MCP Webhook 订阅连续失败达到上限，已自动禁用", "sub", subID, "failures", count, "reason", reason)
		return true
	}
	return false
}
