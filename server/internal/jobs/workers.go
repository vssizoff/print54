package jobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"printsystem/contracts"
	"printsystem/server/internal/apperr"
	"printsystem/server/internal/db"
)

// ExpireJob marks a non-printing job as expired and deletes its files.
func (s *Service) ExpireJob(ctx context.Context, jobID, actorType, actorID string, now time.Time) (contracts.Job, error) {
	var job contracts.Job
	var srcKey, pdfKey *string
	var pcID *string
	err := db.RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		j, err := s.getJobTx(ctx, tx, jobID, true)
		if err != nil {
			return err
		}
		if j.Status == contracts.JobExpired {
			job = j
			return nil
		}
		if contracts.IsTerminalJobStatus(j.Status) {
			// Already completed/cancelled/deleted: nothing to expire.
			job = j
			return nil
		}
		if j.Status == contracts.JobPrinting {
			return apperr.New(apperr.CodeAttemptActive, "Печать уже началась: задание не может истечь во время активной попытки", nil)
		}
		if actorType == "pc" && now.Before(j.ExpiresAt) {
			return apperr.New(apperr.CodeValidation, "Задание ещё не истекло по серверному времени", nil)
		}
		srcKey, pdfKey, pcID = j.SourceStorageKey, j.PDFStorageKey, j.PCID
		newRev := j.Revision + 1
		_, err = tx.Exec(ctx, `UPDATE print_jobs SET status='expired', revision=$2, updated_at=$3, deleted_at=$3,
			source_storage_key=NULL, pdf_storage_key=NULL WHERE id=$1`, jobID, newRev, now)
		if err != nil {
			return err
		}
		if err := s.recordFileDeletionTx(ctx, tx, srcKey, pdfKey, now); err != nil {
			return err
		}
		if err := s.insertEvent(ctx, tx, jobID, "expired", actorType, actorID, string(j.Status), string(contracts.JobExpired), newRev, map[string]any{
			"reason": "expiration",
		}, now); err != nil {
			return err
		}
		if pcID != nil && actorType != "pc" {
			if err := s.devices.AppendEvent(ctx, tx, *pcID, contracts.EventJobExpired, jobID, map[string]any{"reason": "expiration"}, now); err != nil {
				return err
			}
		}
		text := fmt.Sprintf("Срок хранения задания «%s» истёк. Файл удалён. Отправьте документ заново, если нужно напечатать его.", j.SourceFilename)
		if err := s.notifyUser(ctx, tx, j, "expired", text, nil, now); err != nil {
			return err
		}
		job, err = s.getJobTx(ctx, tx, jobID, false)
		return err
	})
	if err != nil {
		return contracts.Job{}, err
	}
	s.deleteStoredFiles(ctx, srcKey, pdfKey)
	return job, nil
}

// RunRetentionLoop performs warning, expiry, device-offline, file cleanup and
// 90-day history cleanup until ctx is cancelled.
func (s *Service) RunRetentionLoop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 15 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	// Run once immediately.
	s.RunRetentionOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.RunRetentionOnce(ctx)
		}
	}
}

func (s *Service) RunRetentionOnce(ctx context.Context) {
	now := s.now().UTC()
	if err := s.sendExpiryWarnings(ctx, now); err != nil && !errors.Is(err, context.Canceled) {
		s.log.Error("expiry warnings", "error", err)
	}
	if err := s.expireDue(ctx, now); err != nil && !errors.Is(err, context.Canceled) {
		s.log.Error("expire due jobs", "error", err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE print_nodes SET status='offline', updated_at=$2
		WHERE status='online' AND revoked_at IS NULL AND (lease_until IS NULL OR lease_until < $1)`, now, now); err != nil && !errors.Is(err, context.Canceled) {
		s.log.Error("mark devices offline", "error", err)
	}
	s.retryFileCleanup(ctx, now)
	if err := s.cleanupHistory(ctx, now); err != nil && !errors.Is(err, context.Canceled) {
		s.log.Error("cleanup history", "error", err)
	}
}

func (s *Service) sendExpiryWarnings(ctx context.Context, now time.Time) error {
	threshold := now.Add(s.warning)
	rows, err := s.pool.Query(ctx, `SELECT `+jobCols+` FROM print_jobs j
		WHERE j.expiry_warning_sent_at IS NULL AND j.expires_at > $1 AND j.expires_at <= $2
		AND j.status IN ('awaiting_configuration','queued','received','failed')`, now, threshold)
	if err != nil {
		return err
	}
	var due []contracts.Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			rows.Close()
			return err
		}
		due = append(due, j)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, j := range due {
		err := db.RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `UPDATE print_jobs SET expiry_warning_sent_at=$2 WHERE id=$1 AND expiry_warning_sent_at IS NULL`, j.ID, now)
			if err != nil || tag.RowsAffected() == 0 {
				return err
			}
			var markup any
			if j.Status == contracts.JobAwaitingConfiguration || j.Status == contracts.JobQueued {
				markup = s.editMarkup(j.ID)
			}
			text := fmt.Sprintf("Задание «%s» будет удалено %s (менее 24 часов). Напечатайте его или отправьте заново.", j.SourceFilename, j.ExpiresAt.UTC().Format("02.01.2006 15:04 UTC"))
			return s.notifyUser(ctx, tx, j, "expiry_warning", text, markup, now)
		})
		if err != nil {
			s.log.Warn("send expiry warning failed", "job_id", j.ID, "error", err)
		}
	}
	return nil
}

func (s *Service) expireDue(ctx context.Context, now time.Time) error {
	rows, err := s.pool.Query(ctx, `SELECT id FROM print_jobs
		WHERE expires_at <= $1 AND status IN ('awaiting_configuration','queued','received','failed')
		ORDER BY expires_at LIMIT 200`, now)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := s.ExpireJob(ctx, id, "system", "", now); err != nil {
			if _, ok := apperr.As(err); !ok {
				s.log.Warn("expire job failed", "job_id", id, "error", err)
			}
		}
	}
	return nil
}

func (s *Service) retryFileCleanup(ctx context.Context, now time.Time) {
	rows, err := s.pool.Query(ctx, `SELECT id, storage_key FROM file_cleanup WHERE deleted_at IS NULL ORDER BY id LIMIT 500`)
	if err != nil {
		return
	}
	type item struct {
		id  int64
		key string
	}
	var items []item
	for rows.Next() {
		var it item
		if rows.Scan(&it.id, &it.key) == nil {
			items = append(items, it)
		}
	}
	rows.Close()
	for _, it := range items {
		if err := s.store.Delete(it.key); err != nil {
			_, _ = s.pool.Exec(ctx, `UPDATE file_cleanup SET attempts=attempts+1, last_error=$2 WHERE id=$1`, it.id, err.Error())
			continue
		}
		_, _ = s.pool.Exec(ctx, `UPDATE file_cleanup SET deleted_at=$2, attempts=attempts+1 WHERE id=$1`, it.id, now)
	}
}

func (s *Service) cleanupHistory(ctx context.Context, now time.Time) error {
	cutoff := now.Add(-s.history)
	if _, err := s.pool.Exec(ctx, `DELETE FROM print_jobs
		WHERE status IN ('completed','cancelled','deleted_on_pc','expired')
		AND COALESCE(completed_at, deleted_at, updated_at) < $1`, cutoff); err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM telegram_outbox WHERE status IN ('sent','failed') AND created_at < $1`, cutoff); err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM file_cleanup WHERE deleted_at IS NOT NULL AND deleted_at < $1`, cutoff); err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM device_inbound_events WHERE received_at < $1`, cutoff); err != nil {
		return err
	}
	_, _ = s.pool.Exec(ctx, `DELETE FROM processed_telegram_updates WHERE processed_at < $1`, cutoff)
	_, _ = s.pool.Exec(ctx, `DELETE FROM telegram_media_groups WHERE last_update_at < $1`, cutoff)
	return nil
}
