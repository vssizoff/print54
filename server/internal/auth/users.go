package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"printsystem/contracts"
	"printsystem/server/internal/apperr"
	"printsystem/server/internal/db"
)

type Service struct {
	pool   *pgxpool.Pool
	admins map[int64]bool
	now    func() time.Time
}

func NewService(pool *pgxpool.Pool, adminIDs []int64) *Service {
	m := make(map[int64]bool, len(adminIDs))
	for _, id := range adminIDs {
		m[id] = true
	}
	return &Service{pool: pool, admins: m, now: time.Now}
}

func (s *Service) IsAdmin(id int64) bool { return s.admins[id] }

func (s *Service) InitSettings(ctx context.Context, defaultAuthEnabled bool, now time.Time) error {
	val, _ := json.Marshal(defaultAuthEnabled)
	_, err := s.pool.Exec(ctx, `INSERT INTO system_settings(key, value, updated_at)
		VALUES ('authorization_enabled', $1::jsonb, $2)
		ON CONFLICT (key) DO NOTHING`, string(val), now)
	return err
}

func (s *Service) IsAuthorizationEnabled(ctx context.Context, q db.Q) (bool, error) {
	if q == nil {
		q = s.pool
	}
	var raw []byte
	err := q.QueryRow(ctx, `SELECT value FROM system_settings WHERE key='authorization_enabled'`).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err != nil {
		var obj struct {
			Enabled bool `json:"enabled"`
		}
		if err2 := json.Unmarshal(raw, &obj); err2 != nil {
			return true, nil
		}
		return obj.Enabled, nil
	}
	return b, nil
}

// TelegramProfile is the display profile delivered with every Telegram update.
type TelegramProfile struct {
	ID        int64
	Username  string
	FirstName string
	LastName  string
}

// SyncTelegramUser upserts a user by numeric Telegram ID. Display fields are
// refreshed; authorization status is never taken from the client.
func (s *Service) SyncTelegramUser(ctx context.Context, p TelegramProfile, now time.Time) (contracts.User, bool, error) {
	var user contracts.User
	created := false
	err := db.RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT telegram_id, username, first_name, last_name, status, created_at, updated_at, last_seen_at
			FROM users WHERE telegram_id=$1 FOR UPDATE`, p.ID)
		var u contracts.User
		var username, first, last *string
		err := row.Scan(&u.TelegramID, &username, &first, &last, &u.Status, &u.CreatedAt, &u.UpdatedAt, &u.LastSeenAt)
		if errors.Is(err, pgx.ErrNoRows) {
			created = true
			status := contracts.UserPending
			enabled, e := s.IsAuthorizationEnabled(ctx, tx)
			if e != nil {
				return e
			}
			autoApproved := false
			if s.admins[p.ID] {
				status = contracts.UserApproved
			} else if !enabled {
				status = contracts.UserApproved
				autoApproved = true
			}
			_, e = tx.Exec(ctx, `INSERT INTO users(telegram_id, username, first_name, last_name, status, created_at, updated_at, last_seen_at, auto_approved)
				VALUES ($1,$2,$3,$4,$5,$6,$6,$6,$7)`,
				p.ID, nullStr(p.Username), nullStr(p.FirstName), nullStr(p.LastName), string(status), now, autoApproved)
			if e != nil {
				return e
			}
			u = contracts.User{TelegramID: p.ID, Username: p.Username, FirstName: p.FirstName, LastName: p.LastName,
				Status: status, CreatedAt: now, UpdatedAt: now, LastSeenAt: &now}
			user = u
			return nil
		}
		if err != nil {
			return err
		}
		u.Username = deref(username)
		u.FirstName = deref(first)
		u.LastName = deref(last)
		// Blocked remains blocked; authorization disable still auto-approves only pending.
		_, err = tx.Exec(ctx, `UPDATE users SET username=$2, first_name=$3, last_name=$4, last_seen_at=$5, updated_at=$5
			WHERE telegram_id=$1`, p.ID, nullStr(p.Username), nullStr(p.FirstName), nullStr(p.LastName), now)
		if err != nil {
			return err
		}
		u.Username, u.FirstName, u.LastName = p.Username, p.FirstName, p.LastName
		u.LastSeenAt = &now
		u.UpdatedAt = now
		user = u
		return nil
	})
	return user, created, err
}

func (s *Service) GetUser(ctx context.Context, id int64) (contracts.User, error) {
	return s.getUser(ctx, s.pool, id)
}

func (s *Service) getUser(ctx context.Context, q db.Q, id int64) (contracts.User, error) {
	var u contracts.User
	var username, first, last *string
	err := q.QueryRow(ctx, `SELECT telegram_id, username, first_name, last_name, status, created_at, updated_at, last_seen_at
		FROM users WHERE telegram_id=$1`, id).Scan(&u.TelegramID, &username, &first, &last, &u.Status, &u.CreatedAt, &u.UpdatedAt, &u.LastSeenAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return u, apperr.New(apperr.CodeNotFound, "пользователь не найден", nil)
	}
	if err != nil {
		return u, err
	}
	u.Username, u.FirstName, u.LastName = deref(username), deref(first), deref(last)
	return u, nil
}

func (s *Service) requireAdmin(adminID int64) error {
	if !s.admins[adminID] {
		return apperr.New(apperr.CodeForbidden, "требуются права администратора", nil)
	}
	return nil
}

// SetUserStatus changes a user's authorization status. Blocking does not
// delete existing jobs (handled separately by admin).
func (s *Service) SetUserStatus(ctx context.Context, adminID, targetID int64, status contracts.UserStatus, now time.Time) (contracts.User, error) {
	if err := s.requireAdmin(adminID); err != nil {
		return contracts.User{}, err
	}
	if status != contracts.UserApproved && status != contracts.UserBlocked && status != contracts.UserPending {
		return contracts.User{}, apperr.New(apperr.CodeValidation, "некорректный статус пользователя", nil)
	}
	var u contracts.User
	err := db.RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE users SET status=$2, auto_approved=FALSE, updated_at=$3 WHERE telegram_id=$1`, targetID, string(status), now)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.New(apperr.CodeNotFound, "пользователь не найден", nil)
		}
		u, err = s.getUser(ctx, tx, targetID)
		return err
	})
	return u, err
}

// SetAuthorizationEnabled toggles auth. When disabled, all pending users are
// approved automatically and marked as auto-approved. When enabled again,
// users who were only auto-approved are returned to pending and must be
// approved manually by an administrator. Blocked users are never unblocked
// and manually approved users keep their access.
func (s *Service) SetAuthorizationEnabled(ctx context.Context, adminID int64, enabled bool, now time.Time) (approved, revoked int64, err error) {
	if err := s.requireAdmin(adminID); err != nil {
		return 0, 0, err
	}
	val, _ := json.Marshal(enabled)
	err = db.RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO system_settings(key, value, updated_at, updated_by_admin_id)
			VALUES ('authorization_enabled', $1::jsonb, $2, $3)
			ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value, updated_at=EXCLUDED.updated_at, updated_by_admin_id=EXCLUDED.updated_by_admin_id`,
			string(val), now, adminID)
		if err != nil {
			return err
		}
		if !enabled {
			tag, err := tx.Exec(ctx, `UPDATE users SET status='approved', auto_approved=TRUE, updated_at=$1 WHERE status='pending'`, now)
			if err != nil {
				return err
			}
			approved = tag.RowsAffected()
		} else {
			tag, err := tx.Exec(ctx, `UPDATE users SET status='pending', auto_approved=FALSE, updated_at=$1 WHERE status='approved' AND auto_approved=TRUE`, now)
			if err != nil {
				return err
			}
			revoked = tag.RowsAffected()
		}
		return nil
	})
	return approved, revoked, err
}

// ListUsers returns users filtered by optional query (numeric ID or name/username).
func (s *Service) ListUsers(ctx context.Context, adminID int64, query string, limit int) ([]contracts.User, error) {
	if err := s.requireAdmin(adminID); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	query = strings.TrimSpace(query)
	var rows pgx.Rows
	var err error
	if query == "" {
		rows, err = s.pool.Query(ctx, `SELECT telegram_id, username, first_name, last_name, status, created_at, updated_at, last_seen_at
			FROM users ORDER BY created_at DESC LIMIT $1`, limit)
	} else {
		like := "%" + query + "%"
		rows, err = s.pool.Query(ctx, `SELECT telegram_id, username, first_name, last_name, status, created_at, updated_at, last_seen_at
			FROM users WHERE CAST(telegram_id AS TEXT) LIKE $1 OR COALESCE(username,'') ILIKE $1 OR COALESCE(first_name,'') ILIKE $1 OR COALESCE(last_name,'') ILIKE $1
			ORDER BY created_at DESC LIMIT $2`, like, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []contracts.User
	for rows.Next() {
		var u contracts.User
		var username, first, last *string
		if err := rows.Scan(&u.TelegramID, &username, &first, &last, &u.Status, &u.CreatedAt, &u.UpdatedAt, &u.LastSeenAt); err != nil {
			return nil, err
		}
		u.Username, u.FirstName, u.LastName = deref(username), deref(first), deref(last)
		out = append(out, u)
	}
	return out, rows.Err()
}

// ListPendingUsers returns pending users for admin notifications.
func (s *Service) ListPendingUsers(ctx context.Context) ([]contracts.User, error) {
	rows, err := s.pool.Query(ctx, `SELECT telegram_id, username, first_name, last_name, status, created_at, updated_at, last_seen_at
		FROM users WHERE status='pending' ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []contracts.User
	for rows.Next() {
		var u contracts.User
		var username, first, last *string
		if err := rows.Scan(&u.TelegramID, &username, &first, &last, &u.Status, &u.CreatedAt, &u.UpdatedAt, &u.LastSeenAt); err != nil {
			return nil, err
		}
		u.Username, u.FirstName, u.LastName = deref(username), deref(first), deref(last)
		out = append(out, u)
	}
	return out, rows.Err()
}

// GetPreferences returns the user's last confirmed settings for a printer only
// when the capability hash still matches; otherwise nil.
func (s *Service) GetPreferences(ctx context.Context, userID int64, printerID, capsHash string) (*contracts.PrintSettings, error) {
	var raw []byte
	var storedHash string
	err := s.pool.QueryRow(ctx, `SELECT settings, capabilities_hash FROM user_printer_preferences WHERE user_telegram_id=$1 AND printer_id=$2`,
		userID, printerID).Scan(&raw, &storedHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if storedHash != capsHash {
		return nil, nil
	}
	var ps contracts.PrintSettings
	if err := json.Unmarshal(raw, &ps); err != nil {
		return nil, nil
	}
	return &ps, nil
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func nullStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

var _ = fmt.Sprintf
