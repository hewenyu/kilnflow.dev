package codexmcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/hewenyu/kilnflow.dev/internal/mcp"
	"github.com/hewenyu/kilnflow.dev/internal/randtoken"
	"github.com/hewenyu/kilnflow.dev/internal/secretbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/ai"
)

type webhookOutboxPayload struct {
	SubscriptionID string `json:"subscription_id"`
	EventID        string `json:"event_id"`
	EventName      string `json:"event_name"`
	Body           []byte `json:"body"`
}

func (d *Driver) ListEvents(context.Context) ([]mcp.EventDef, error) {
	repoSchema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"repo": map[string]any{"type": "string", "maxLength": 200},
		},
	}
	return []mcp.EventDef{
		{
			Name:        EventReviewReady,
			Description: "当有云端 AI 审计任务就绪时触发。",
			Delivery:    []string{"webhook"},
			InputSchema: repoSchema,
		},
		{
			Name:        EventReviewCancelled,
			Description: "当云端 AI 审计任务被取消时触发。",
			Delivery:    []string{"webhook"},
			InputSchema: repoSchema,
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
		if err := json.Unmarshal(req.Arguments, &args); err != nil {
			return nil, mcp.NewRPCError(mcp.CodeInvalidParams, "invalid event arguments", nil)
		}
	}
	subID := "sub_" + randtoken.New(12)
	sealed, err := secretbox.Seal(d.cfg.MasterKey, []byte("ai_sub:"+subID), secret)
	if err != nil {
		return nil, fmt.Errorf("加密回调密钥失败：%w", err)
	}
	now := d.now()
	if _, err := d.db.Exec(ctx, `INSERT INTO ai_cloud_subscriptions (
		id, event_name, repo_filter, arguments, callback_url, secret_ciphertext, secret_wrapped_dek, state, created_at, updated_at
	) VALUES ($1,$2,$3,$4,$5,$6,$7,'active',$8,$8)`,
		subID, req.Name, strings.ToLower(strings.TrimSpace(args.Repo)), req.Arguments, req.Delivery.URL,
		sealed.Ciphertext, sealed.WrappedDEK, now); err != nil {
		return nil, err
	}
	return &mcp.SubscribeResponse{ID: subID}, nil
}

func (d *Driver) Unsubscribe(ctx context.Context, req mcp.UnsubscribeRequest) error {
	_, err := d.db.Exec(ctx, `UPDATE ai_cloud_subscriptions SET state='unsubscribed', updated_at=$3
		WHERE event_name=$1 AND callback_url=$2 AND state='active'`,
		req.Name, req.Delivery.URL, d.now())
	return err
}

func (d *Driver) NotifyReady(ctx context.Context, sig ai.RunSignal) error {
	return d.enqueueEvent(ctx, EventReviewReady, sig)
}

func (d *Driver) NotifyCancelled(ctx context.Context, sig ai.RunSignal) error {
	return d.enqueueEvent(ctx, EventReviewCancelled, sig)
}

func (d *Driver) enqueueEvent(ctx context.Context, eventName string, sig ai.RunSignal) error {
	if d.outbox == nil {
		return nil
	}
	rows, err := d.db.Query(ctx, `SELECT id, repo_filter FROM ai_cloud_subscriptions WHERE event_name=$1 AND state='active'`, eventName)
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
		if err := d.outbox.Enqueue(ctx, d.db, dedupe, KindWebhook, webhookOutboxPayload{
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
		return err
	}
	if !res.Accepted {
		return fmt.Errorf("回调返回 HTTP %d", res.Status)
	}
	return nil
}
