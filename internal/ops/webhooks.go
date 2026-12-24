package ops

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/haoyiyin/basjoo/internal/crypto"
	"github.com/haoyiyin/basjoo/internal/models"
)

// Webhook constants.
const (
	WebhookTimeoutSeconds     = 5
	WebhookMaxAttempts        = 3
	WebhookBackoffBaseSeconds = 30
	WebhookBatchSize          = 50
	SignatureHeader           = "X-Basjoo-Signature"
)

// WebhookEvents is the frozen set of event names this build can emit.
var WebhookEvents = map[string]bool{
	"session.created":    true,
	"session.closed":     true,
	"message.created":    true,
	"message.unanswered": true,
	"handoff.requested":  true,
	"lead.created":       true,
	"document.indexed":   true,
}

// DBExecer accepts either a *sql.DB or a *sql.Tx for enqueue operations.
type DBExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// DrainStats holds per-outcome counts for a drain tick.
type DrainStats struct {
	Delivered int `json:"delivered"`
	Retrying  int `json:"retrying"`
	Failed    int `json:"failed"`
	Skipped   int `json:"skipped"`
}

type webhookPayload struct {
	Event     string         `json:"event"`
	Timestamp string         `json:"timestamp"`
	AgentID   string         `json:"agent_id"`
	Data      map[string]any `json:"data"`
}

// BuildPayload serialises one webhook body; the stored bytes are signed bytes.
func BuildPayload(event, agentID string, data map[string]any) (string, error) {
	if !WebhookEvents[event] {
		return "", fmt.Errorf("Unknown webhook event: %s", event)
	}
	payload := webhookPayload{
		Event:     event,
		Timestamp: formatPythonISO(time.Now().UTC()),
		AgentID:   agentID,
		Data:      data,
	}
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(payload); err != nil {
		return "", err
	}
	return strings.TrimRight(buffer.String(), "\n"), nil
}

// SignPayload returns "sha256=<hex hmac>" over the exact body bytes.
func SignPayload(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func agentHasWebhook(agent *models.Agent) bool {
	return agent != nil && agent.WebhookURL != nil && *agent.WebhookURL != ""
}

// EnqueueWebhook inserts a pending delivery in the caller's transaction.
func EnqueueWebhook(ctx context.Context, exec DBExecer, agent *models.Agent, event string, data map[string]any) error {
	if !agentHasWebhook(agent) {
		return nil
	}
	if exec == nil {
		return errors.New("nil executor")
	}
	payload, err := BuildPayload(event, agent.ID, data)
	if err != nil {
		return err
	}
	now := formatSQLTime(time.Now().UTC().Truncate(time.Microsecond))
	_, err = exec.ExecContext(ctx, `INSERT INTO webhook_deliveries (id, agent_id, event, payload, status, attempts, created_at) VALUES (?, ?, ?, ?, 'pending', 0, ?)`,
		uuid.NewString(), agent.ID, event, payload, now)
	return err
}

// EnqueueWebhookForAgentID performs one lightweight lookup then enqueues.
func EnqueueWebhookForAgentID(ctx context.Context, sqlDB *sql.DB, agentID, event string, data map[string]any) error {
	if agentID == "" || sqlDB == nil {
		return nil
	}
	row := sqlDB.QueryRowContext(ctx, `SELECT id, webhook_url FROM agents WHERE id = ? LIMIT 1`, agentID)
	var id string
	var webhookURL sql.NullString
	err := row.Scan(&id, &webhookURL)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	agent := &models.Agent{ID: id}
	if webhookURL.Valid {
		value := webhookURL.String
		agent.WebhookURL = &value
	}
	return EnqueueWebhook(ctx, sqlDB, agent, event, data)
}

func leadAny(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

// EnqueueLeadCreated queues the lead.created event for a newly added lead.
func EnqueueLeadCreated(ctx context.Context, exec DBExecer, agent *models.Agent, lead *models.Lead) error {
	data := map[string]any{
		"lead_id":    "",
		"session_id": nil,
		"email":      nil,
		"name":       nil,
		"source":     nil,
	}
	if lead != nil {
		data["lead_id"] = lead.ID
		data["session_id"] = leadAny(lead.SessionID)
		data["email"] = leadAny(lead.Email)
		data["name"] = leadAny(lead.Name)
		data["source"] = lead.Source
	}
	return EnqueueWebhook(ctx, exec, agent, "lead.created", data)
}

func decryptSecret(enc *crypto.Encryptor, stored string) string {
	if stored == "" {
		return ""
	}
	if enc == nil && crypto.IsEncrypted(stored) {
		return ""
	}
	decrypted, err := enc.Decrypt(stored)
	if err != nil {
		return ""
	}
	return decrypted
}

func boundedError(message string, limit int) string {
	joined := strings.Join(strings.Fields(message), " ")
	runes := []rune(joined)
	if len(runes) > limit {
		runes = runes[:limit]
	}
	return string(runes)
}

type pendingDelivery struct {
	id            string
	agentID       string
	event         string
	payload       string
	status        string
	attempts      int
	lastError     sql.NullString
	nextAttemptAt models.NullFlexTime
	deliveredAt   models.NullFlexTime
	createdAt     models.FlexTime
}

func nullableTime(value *time.Time) any {
	if value == nil {
		return nil
	}
	return formatSQLTime(*value)
}

func nullableStringPtr(value sql.NullString) any {
	if !value.Valid {
		return nil
	}
	return value.String
}

// DrainPendingWebhooks delivers one bounded batch of pending deliveries.
func DrainPendingWebhooks(ctx context.Context, sqlDB *sql.DB, enc *crypto.Encryptor, client *http.Client, limit int, now time.Time) (DrainStats, error) {
	stats := DrainStats{}
	if sqlDB == nil {
		return stats, errors.New("nil database")
	}
	if limit <= 0 {
		limit = WebhookBatchSize
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	rows, err := sqlDB.QueryContext(ctx, `SELECT id, agent_id, event, payload, status, attempts, last_error, next_attempt_at, delivered_at, created_at FROM webhook_deliveries WHERE status = 'pending' ORDER BY created_at ASC, id ASC`)
	if err != nil {
		return stats, err
	}
	pending := make([]pendingDelivery, 0)
	for rows.Next() {
		var item pendingDelivery
		if err := rows.Scan(&item.id, &item.agentID, &item.event, &item.payload, &item.status, &item.attempts, &item.lastError, &item.nextAttemptAt, &item.deliveredAt, &item.createdAt); err != nil {
			rows.Close()
			return stats, err
		}
		pending = append(pending, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return stats, err
	}
	rows.Close()

	due := make([]pendingDelivery, 0, limit)
	for _, item := range pending {
		if item.nextAttemptAt.Valid && item.nextAttemptAt.Time.After(now) {
			continue
		}
		due = append(due, item)
		if len(due) >= limit {
			break
		}
	}
	if len(due) == 0 {
		return stats, nil
	}

	if client == nil {
		client = &http.Client{}
	}

	for _, item := range due {
		var agentID string
		var webhookURL sql.NullString
		var webhookSecret sql.NullString
		err := sqlDB.QueryRowContext(ctx, `SELECT id, webhook_url, webhook_secret FROM agents WHERE id = ? LIMIT 1`, item.agentID).
			Scan(&agentID, &webhookURL, &webhookSecret)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return stats, err
		}

		if !webhookURL.Valid || webhookURL.String == "" {
			lastError := "Agent has no webhook endpoint configured"
			if _, err := sqlDB.ExecContext(ctx, `UPDATE webhook_deliveries SET status = ?, last_error = ? WHERE id = ?`, "failed", lastError, item.id); err != nil {
				return stats, err
			}
			stats.Failed++
			continue
		}

		secret := ""
		if webhookSecret.Valid {
			secret = decryptSecret(enc, webhookSecret.String)
		}
		body := []byte(item.payload)
		postErr := postWebhook(ctx, client, webhookURL.String, body, secret)
		if postErr != nil {
			attempts := item.attempts + 1
			lastError := boundedError(postErr.Error(), 500)
			if attempts >= WebhookMaxAttempts {
				if _, err := sqlDB.ExecContext(ctx, `UPDATE webhook_deliveries SET status = ?, attempts = ?, last_error = ? WHERE id = ?`,
					"failed", attempts, lastError, item.id); err != nil {
					return stats, err
				}
				stats.Failed++
			} else {
				delay := time.Duration(WebhookBackoffBaseSeconds) * time.Second * (1 << (attempts - 1))
				next := now.Add(delay).UTC()
				if _, err := sqlDB.ExecContext(ctx, `UPDATE webhook_deliveries SET status = ?, attempts = ?, last_error = ?, next_attempt_at = ? WHERE id = ?`,
					"pending", attempts, lastError, nullableTime(&next), item.id); err != nil {
					return stats, err
				}
				stats.Retrying++
			}
			continue
		}

		deliveredAt := time.Now().UTC().Truncate(time.Microsecond)
		if _, err := sqlDB.ExecContext(ctx, `UPDATE webhook_deliveries SET status = ?, delivered_at = ?, last_error = NULL WHERE id = ?`,
			"delivered", formatSQLTime(deliveredAt), item.id); err != nil {
			return stats, err
		}
		stats.Delivered++
	}
	return stats, nil
}

func postWebhook(ctx context.Context, client *http.Client, url string, body []byte, secret string) error {
	requestCtx, cancel := context.WithTimeout(ctx, time.Duration(WebhookTimeoutSeconds)*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(SignatureHeader, SignPayload(secret, body))
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	return nil
}
