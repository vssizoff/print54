// Package telegramoutbox implements a durable, retrying outbox for Telegram
// API calls so notifications survive restarts and temporary API failures.
package telegramoutbox

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"printsystem/server/internal/db"
	"printsystem/server/internal/telegram"
)

type Envelope struct {
	Method string         `json:"method"`
	Params map[string]any `json:"params"`
	JobID  string         `json:"job_id,omitempty"`
}

type Outbox struct {
	pool       *pgxpool.Pool
	client     *telegram.Client
	log        *slog.Logger
	now        func() time.Time
	pollPeriod time.Duration
}

func New(pool *pgxpool.Pool, client *telegram.Client, log *slog.Logger) *Outbox {
	return &Outbox{pool: pool, client: client, log: log, now: time.Now, pollPeriod: 500 * time.Millisecond}
}

// Enqueue inserts a message into the outbox inside the caller's transaction
// (or pool). Duplicate idempotency keys are ignored.
func (o *Outbox) Enqueue(ctx context.Context, q db.Q, idempotencyKey string, chatID int64, method string, params map[string]any, now time.Time) error {
	return o.EnqueueJob(ctx, q, idempotencyKey, chatID, method, params, "", now)
}

// EnqueueJob additionally tracks the resulting telegram_message_id on a job.
func (o *Outbox) EnqueueJob(ctx context.Context, q db.Q, idempotencyKey string, chatID int64, method string, params map[string]any, jobID string, now time.Time) error {
	if q == nil {
		q = o.pool
	}
	env := Envelope{Method: method, Params: params, JobID: jobID}
	payload, err := json.Marshal(env)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `INSERT INTO telegram_outbox(id, idempotency_key, chat_id, payload, status, attempts, next_attempt_at, created_at)
		VALUES ($1,$2,$3,$4::jsonb,'pending',0,$5,$5)
		ON CONFLICT (idempotency_key) DO NOTHING`,
		uuid.NewString(), idempotencyKey, chatID, string(payload), now)
	return err
}

// ProcessOnce sends due messages. It is exported for tests.
func (o *Outbox) ProcessOnce(ctx context.Context) (int, error) {
	sent := 0
	for {
		if ctx.Err() != nil {
			return sent, ctx.Err()
		}
		processed, err := o.processOne(ctx)
		if err != nil {
			return sent, err
		}
		if !processed {
			return sent, nil
		}
		sent++
	}
}

func (o *Outbox) processOne(ctx context.Context) (bool, error) {
	var (
		processed bool
		now       = o.now().UTC()
	)
	err := db.RunInTx(ctx, o.pool, func(tx pgx.Tx) error {
		var id, key string
		var chatID int64
		var payload []byte
		var attempts int
		err := tx.QueryRow(ctx, `SELECT id, idempotency_key, chat_id, payload, attempts
			FROM telegram_outbox WHERE status='pending' AND next_attempt_at <= $1
			ORDER BY created_at LIMIT 1 FOR UPDATE SKIP LOCKED`, now).Scan(&id, &key, &chatID, &payload, &attempts)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		processed = true
		var env Envelope
		if err := json.Unmarshal(payload, &env); err != nil {
			_, _ = tx.Exec(ctx, `UPDATE telegram_outbox SET status='failed', attempts=attempts+1, last_error=$2 WHERE id=$1`, id, "invalid payload")
			return nil
		}
		params := env.Params
		if params == nil {
			params = map[string]any{}
		}
		if _, ok := params["chat_id"]; !ok {
			params["chat_id"] = chatID
		}
		callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		result, callErr := o.client.Call(callCtx, env.Method, params)
		cancel()
		attempts++
		if callErr == nil {
			_, err = tx.Exec(ctx, `UPDATE telegram_outbox SET status='sent', attempts=$2, sent_at=$3, last_error=NULL WHERE id=$1`, id, attempts, now)
			if err != nil {
				return err
			}
			if env.JobID != "" && len(result) > 0 {
				var msg struct {
					MessageID int64 `json:"message_id"`
				}
				if json.Unmarshal(result, &msg) == nil && msg.MessageID > 0 {
					_, err = tx.Exec(ctx, `UPDATE print_jobs SET telegram_message_id=$2, telegram_chat_id=$3 WHERE id=$1`, env.JobID, msg.MessageID, chatID)
					return err
				}
			}
			return nil
		}
		delay := backoff(attempts, callErr)
		status := "pending"
		if attempts >= 20 {
			status = "failed"
		}
		msg := truncate(callErr.Error(), 500)
		o.log.Warn("telegram outbox delivery failed", "key", key, "attempts", attempts, "error", msg)
		_, err = tx.Exec(ctx, `UPDATE telegram_outbox SET status=$2, attempts=$3, next_attempt_at=$4, last_error=$5 WHERE id=$1`,
			id, status, attempts, now.Add(delay), msg)
		return err
	})
	return processed, err
}

func backoff(attempts int, err error) time.Duration {
	if ae, ok := err.(*telegram.APIError); ok && ae.RetryAfter > 0 {
		return time.Duration(ae.RetryAfter) * time.Second
	}
	d := time.Duration(1<<min(attempts, 6)) * time.Second
	if d > 5*time.Minute {
		d = 5 * time.Minute
	}
	return d
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// Run processes the outbox until ctx is cancelled.
func (o *Outbox) Run(ctx context.Context) {
	t := time.NewTicker(o.pollPeriod)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := o.ProcessOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
				o.log.Error("telegram outbox loop", "error", err)
			}
		}
	}
}

// Stats returns counts by status for admin diagnostics.
func (o *Outbox) FailedCount(ctx context.Context) (int64, error) {
	var n int64
	err := o.pool.QueryRow(ctx, `SELECT count(*) FROM telegram_outbox WHERE status='failed'`).Scan(&n)
	return n, err
}

var _ = strings.TrimSpace
