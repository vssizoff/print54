// Package devices implements PC enrollment, device authentication, heartbeats,
// connection leases and the durable per-device event outbox.
package devices

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"printsystem/contracts"
	"printsystem/server/internal/apperr"
	"printsystem/server/internal/db"
)

type Service struct {
	pool      *pgxpool.Pool
	admins    map[int64]bool
	lease     time.Duration
	heartbeat time.Duration
	enrollTTL time.Duration
	now       func() time.Time
	onEvent   func(pcID string, evt contracts.DeviceEvent)
}

type Option func(*Service)

func WithClock(fn func() time.Time) Option { return func(s *Service) { s.now = fn } }
func WithLease(lease, heartbeat time.Duration) Option {
	return func(s *Service) {
		if lease > 0 {
			s.lease = lease
		}
		if heartbeat > 0 {
			s.heartbeat = heartbeat
		}
	}
}
func WithEventHook(fn func(pcID string, evt contracts.DeviceEvent)) Option {
	return func(s *Service) { s.onEvent = fn }
}

// SetEventHook installs a callback invoked after a durable event is written.
func (s *Service) SetEventHook(fn func(pcID string, evt contracts.DeviceEvent)) {
	s.onEvent = fn
}

func New(pool *pgxpool.Pool, adminIDs []int64, enrollTTL, lease, heartbeat time.Duration) *Service {
	admins := map[int64]bool{}
	for _, id := range adminIDs {
		admins[id] = true
	}
	if lease <= 0 {
		lease = contracts.DefaultConnectionLease
	}
	if heartbeat <= 0 {
		heartbeat = contracts.DefaultHeartbeatInterval
	}
	if enrollTTL <= 0 {
		enrollTTL = 24 * time.Hour
	}
	return &Service{pool: pool, admins: admins, lease: lease, heartbeat: heartbeat, enrollTTL: enrollTTL, now: time.Now}
}

func (s *Service) Lease() time.Duration             { return s.lease }
func (s *Service) HeartbeatInterval() time.Duration { return s.heartbeat }

func hashSecret(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func (s *Service) requireAdmin(adminID int64) error {
	if !s.admins[adminID] {
		return apperr.New(apperr.CodeForbidden, "требуются права администратора", nil)
	}
	return nil
}

// CreateEnrollmentToken generates a one-time 24h registration token. Only its
// hash is stored; the plaintext is returned once to the admin.
func (s *Service) CreateEnrollmentToken(ctx context.Context, adminID int64, now time.Time) (string, time.Time, error) {
	if err := s.requireAdmin(adminID); err != nil {
		return "", time.Time{}, err
	}
	tok, err := randomToken(24)
	if err != nil {
		return "", time.Time{}, err
	}
	exp := now.Add(s.enrollTTL)
	_, err = s.pool.Exec(ctx, `INSERT INTO device_enrollment_tokens(id, token_hash, created_by_admin_id, created_at, expires_at)
		VALUES ($1,$2,$3,$4,$5)`, uuid.NewString(), hashSecret(tok), adminID, now, exp)
	if err != nil {
		return "", time.Time{}, err
	}
	return tok, exp, nil
}

type EnrollRequest struct {
	Token        string `json:"token"`
	Platform     string `json:"platform"`
	Hostname     string `json:"hostname"`
	OSRelease    string `json:"os_release"`
	AgentVersion string `json:"agent_version"`
	Credential   string `json:"credential,omitempty"`
	DisplayName  string `json:"display_name,omitempty"`
}

type EnrollResponse struct {
	PCID              string    `json:"pc_id"`
	Credential        string    `json:"credential,omitempty"`
	ServerTime        time.Time `json:"server_time"`
	HeartbeatInterval string    `json:"heartbeat_interval"`
	ConnectionLease   string    `json:"connection_lease"`
	LeaseUntil        time.Time `json:"lease_until"`
	SyncCursor        int64     `json:"sync_cursor"`
}

// Enroll atomically consumes a one-time token and creates a print node.
func (s *Service) Enroll(ctx context.Context, req EnrollRequest, now time.Time) (EnrollResponse, error) {
	if req.Token == "" {
		return EnrollResponse{}, apperr.New(apperr.CodeInvalidToken, "не указан токен регистрации", nil)
	}
	if req.Platform != "windows" && req.Platform != "linux" {
		return EnrollResponse{}, apperr.New(apperr.CodeValidation, "platform должен быть windows или linux", nil)
	}
	secret := req.Credential
	generated := false
	if len(secret) < 32 {
		tok, err := randomToken(32)
		if err != nil {
			return EnrollResponse{}, err
		}
		secret = tok
		generated = true
	}
	name := strings.TrimSpace(req.DisplayName)
	if name == "" {
		name = strings.TrimSpace(req.Hostname)
	}
	if name == "" {
		name = "ПК печати"
	}
	if len(name) > 80 {
		name = name[:80]
	}
	pcID := uuid.NewString()
	leaseUntil := now.Add(s.lease)
	err := db.RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		var tokenID string
		var expiresAt time.Time
		var usedAt *time.Time
		err := tx.QueryRow(ctx, `SELECT id, expires_at, used_at FROM device_enrollment_tokens WHERE token_hash=$1 FOR UPDATE`,
			hashSecret(req.Token)).Scan(&tokenID, &expiresAt, &usedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.New(apperr.CodeInvalidToken, "токен регистрации недействителен", nil)
		}
		if err != nil {
			return err
		}
		if usedAt != nil {
			return apperr.New(apperr.CodeInvalidToken, "токен регистрации уже использован", nil)
		}
		if !now.Before(expiresAt) {
			return apperr.New(apperr.CodeInvalidToken, "срок действия токена регистрации истёк", nil)
		}
		_, err = tx.Exec(ctx, `UPDATE device_enrollment_tokens SET used_at=$2, used_by_pc_id=$3 WHERE id=$1`, tokenID, now, pcID)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO print_nodes(id, display_name, platform, os_release, agent_version, credential_hash, status, last_seen_at, lease_until, last_sync_cursor, created_at, updated_at)
			VALUES ($1,$2,$3,$4,$5,$6,'online',$7,$8,0,$7,$7)`,
			pcID, name, req.Platform, nullStr(req.OSRelease), nullStr(req.AgentVersion), hashSecret(secret), now, leaseUntil)
		return err
	})
	if err != nil {
		return EnrollResponse{}, err
	}
	resp := EnrollResponse{
		PCID:              pcID,
		ServerTime:        now,
		HeartbeatInterval: s.heartbeat.String(),
		ConnectionLease:   s.lease.String(),
		LeaseUntil:        leaseUntil,
		SyncCursor:        0,
	}
	if generated {
		resp.Credential = secret
	}
	return resp, nil
}

// Authenticate validates a PC credential. Credentials are high-entropy random
// tokens, stored only as SHA-256 hashes.
func (s *Service) Authenticate(ctx context.Context, pcID, secret string) (contracts.PrintNode, error) {
	if pcID == "" || secret == "" {
		return contracts.PrintNode{}, apperr.New(apperr.CodeUnauthorized, "не указаны данные устройства", nil)
	}
	var (
		node    contracts.PrintNode
		cred    string
		revoked *time.Time
	)
	err := s.pool.QueryRow(ctx, `SELECT id, display_name, platform, COALESCE(os_release,''), COALESCE(agent_version,''), credential_hash,
		status, last_seen_at, lease_until, last_sync_cursor, created_at, updated_at, revoked_at
		FROM print_nodes WHERE id=$1`, pcID).Scan(&node.ID, &node.DisplayName, &node.Platform, &node.OSRelease, &node.AgentVersion, &cred,
		&node.Status, &node.LastSeenAt, &node.LeaseUntil, &node.LastSyncCursor, &node.CreatedAt, &node.UpdatedAt, &revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		return contracts.PrintNode{}, apperr.New(apperr.CodeUnauthorized, "устройство не найдено", nil)
	}
	if err != nil {
		return contracts.PrintNode{}, err
	}
	want := hashSecret(secret)
	if subtle.ConstantTimeCompare([]byte(cred), []byte(want)) != 1 {
		return contracts.PrintNode{}, apperr.New(apperr.CodeUnauthorized, "неверный credential устройства", nil)
	}
	if revoked != nil {
		return contracts.PrintNode{}, apperr.New(apperr.CodePCRevoked, "доступ ПК отозван", nil)
	}
	node.RevokedAt = revoked
	node.Status = s.effectiveStatus(node, s.now())
	return node, nil
}

func (s *Service) effectiveStatus(n contracts.PrintNode, now time.Time) contracts.DeviceStatus {
	if n.RevokedAt != nil {
		return contracts.DeviceRevoked
	}
	if n.LeaseUntil != nil && now.Before(*n.LeaseUntil) && n.Status == contracts.DeviceOnline {
		return contracts.DeviceOnline
	}
	return contracts.DeviceOffline
}

type HeartbeatRequest struct {
	AgentVersion    string    `json:"agent_version"`
	OSRelease       string    `json:"os_release"`
	LocalSyncCursor int64     `json:"local_sync_cursor"`
	ServiceStatus   string    `json:"service_status"`
	ClientTime      time.Time `json:"client_time"`
}

type HeartbeatResponse struct {
	ServerTime        time.Time      `json:"server_time"`
	LeaseUntil        time.Time      `json:"lease_until"`
	HeartbeatInterval string         `json:"heartbeat_interval"`
	ConnectionLease   string         `json:"connection_lease"`
	Flags             map[string]any `json:"flags"`
}

func (s *Service) Heartbeat(ctx context.Context, pcID string, req HeartbeatRequest, now time.Time) (HeartbeatResponse, error) {
	leaseUntil := now.Add(s.lease)
	tag, err := s.pool.Exec(ctx, `UPDATE print_nodes SET status='online', last_seen_at=$2, lease_until=$3, updated_at=$2,
		agent_version=COALESCE(NULLIF($4,''), agent_version),
		os_release=COALESCE(NULLIF($5,''), os_release),
		last_sync_cursor=GREATEST(last_sync_cursor, $6)
		WHERE id=$1 AND revoked_at IS NULL`, pcID, now, leaseUntil, req.AgentVersion, req.OSRelease, req.LocalSyncCursor)
	if err != nil {
		return HeartbeatResponse{}, err
	}
	if tag.RowsAffected() == 0 {
		return HeartbeatResponse{}, apperr.New(apperr.CodePCRevoked, "ПК отозван или не найден", nil)
	}
	if req.LocalSyncCursor > 0 {
		_, _ = s.pool.Exec(ctx, `UPDATE device_outbox_events SET acked_at=$2 WHERE pc_id=$1 AND id <= $3 AND acked_at IS NULL`,
			pcID, now, req.LocalSyncCursor)
	}
	return HeartbeatResponse{
		ServerTime:        now,
		LeaseUntil:        leaseUntil,
		HeartbeatInterval: s.heartbeat.String(),
		ConnectionLease:   s.lease.String(),
		Flags:             map[string]any{},
	}, nil
}

func (s *Service) GetNode(ctx context.Context, pcID string) (contracts.PrintNode, error) {
	n, err := s.getNode(ctx, s.pool, pcID)
	if err != nil {
		return n, err
	}
	n.Status = s.effectiveStatus(n, s.now())
	return n, nil
}

func (s *Service) getNode(ctx context.Context, q db.Q, pcID string) (contracts.PrintNode, error) {
	var n contracts.PrintNode
	var osRel, agent *string
	err := q.QueryRow(ctx, qstr, pcID).Scan(&n.ID, &n.DisplayName, &n.Platform, &osRel, &agent,
		&n.Status, &n.LastSeenAt, &n.LeaseUntil, &n.LastSyncCursor, &n.CreatedAt, &n.UpdatedAt, &n.RevokedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return n, apperr.New(apperr.CodeNotFound, "ПК не найден", nil)
	}
	if err != nil {
		return n, err
	}
	n.OSRelease, n.AgentVersion = deref(osRel), deref(agent)
	return n, nil
}

const qstr = `SELECT id, display_name, platform, os_release, agent_version, status, last_seen_at, lease_until, last_sync_cursor, created_at, updated_at, revoked_at FROM print_nodes WHERE id=$1`

// LeaseInfo returns the node lease and revocation state for edit policy checks.
func (s *Service) LeaseInfo(ctx context.Context, q db.Q, pcID string) (*time.Time, *time.Time, error) {
	if q == nil {
		q = s.pool
	}
	var lease, revoked *time.Time
	err := q.QueryRow(ctx, `SELECT lease_until, revoked_at FROM print_nodes WHERE id=$1`, pcID).Scan(&lease, &revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, apperr.New(apperr.CodeNotFound, "ПК не найден", nil)
	}
	return lease, revoked, err
}

func (s *Service) ListNodes(ctx context.Context, adminID int64) ([]contracts.PrintNode, error) {
	if err := s.requireAdmin(adminID); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT id, display_name, platform, COALESCE(os_release,''), COALESCE(agent_version,''), status,
		last_seen_at, lease_until, last_sync_cursor, created_at, updated_at, revoked_at FROM print_nodes ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := s.now()
	var out []contracts.PrintNode
	for rows.Next() {
		var n contracts.PrintNode
		if err := rows.Scan(&n.ID, &n.DisplayName, &n.Platform, &n.OSRelease, &n.AgentVersion, &n.Status,
			&n.LastSeenAt, &n.LeaseUntil, &n.LastSyncCursor, &n.CreatedAt, &n.UpdatedAt, &n.RevokedAt); err != nil {
			return nil, err
		}
		n.Status = s.effectiveStatus(n, now)
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *Service) RenameNode(ctx context.Context, adminID int64, pcID, name string, now time.Time) (contracts.PrintNode, error) {
	if err := s.requireAdmin(adminID); err != nil {
		return contracts.PrintNode{}, err
	}
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 80 {
		return contracts.PrintNode{}, apperr.New(apperr.CodeValidation, "имя ПК должно быть от 1 до 80 символов", nil)
	}
	tag, err := s.pool.Exec(ctx, `UPDATE print_nodes SET display_name=$2, updated_at=$3 WHERE id=$1`, pcID, name, now)
	if err != nil {
		return contracts.PrintNode{}, err
	}
	if tag.RowsAffected() == 0 {
		return contracts.PrintNode{}, apperr.New(apperr.CodeNotFound, "ПК не найден", nil)
	}
	_ = s.AppendEvent(ctx, nil, pcID, contracts.EventPrinterRefresh, "", map[string]any{"reason": "pc_renamed"}, now)
	return s.GetNode(ctx, pcID)
}

func (s *Service) RevokeNode(ctx context.Context, adminID int64, pcID string, now time.Time) (contracts.PrintNode, error) {
	if err := s.requireAdmin(adminID); err != nil {
		return contracts.PrintNode{}, err
	}
	tag, err := s.pool.Exec(ctx, `UPDATE print_nodes SET status='revoked', revoked_at=$2, lease_until=NULL, updated_at=$2 WHERE id=$1 AND revoked_at IS NULL`, pcID, now)
	if err != nil {
		return contracts.PrintNode{}, err
	}
	if tag.RowsAffected() == 0 {
		// Already revoked or absent.
		n, gerr := s.GetNode(ctx, pcID)
		if gerr != nil {
			return contracts.PrintNode{}, gerr
		}
		if n.RevokedAt == nil {
			return contracts.PrintNode{}, apperr.New(apperr.CodeNotFound, "ПК не найден", nil)
		}
		return n, nil
	}
	_ = s.AppendEvent(ctx, nil, pcID, contracts.EventPCRevoked, "", nil, now)
	return s.GetNode(ctx, pcID)
}

// AppendEvent writes a durable server event for a PC and signals the WS hub.
func (s *Service) AppendEvent(ctx context.Context, q db.Q, pcID, eventType, jobID string, payload map[string]any, now time.Time) error {
	if q == nil {
		q = s.pool
	}
	if payload == nil {
		payload = map[string]any{}
	}
	payloadJSON, _ := json.Marshal(payload)
	var jobIDArg any
	if jobID != "" {
		jobIDArg = jobID
	}
	var id int64
	err := q.QueryRow(ctx, `INSERT INTO device_outbox_events(pc_id, event_type, job_id, payload, created_at)
		VALUES ($1,$2,$3,$4::jsonb,$5) RETURNING id`, pcID, eventType, jobIDArg, string(payloadJSON), now).Scan(&id)
	if err != nil {
		return err
	}
	if s.onEvent != nil {
		s.onEvent(pcID, contracts.DeviceEvent{ID: id, PCID: pcID, Type: eventType, JobID: jobID, Payload: payload, CreatedAt: now})
	}
	return nil
}

func (s *Service) ListEvents(ctx context.Context, pcID string, cursor int64, limit int) ([]contracts.DeviceEvent, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := s.pool.Query(ctx, `SELECT id, pc_id, event_type, COALESCE(job_id::text,''), payload, created_at
		FROM device_outbox_events WHERE pc_id=$1 AND id > $2 ORDER BY id LIMIT $3`, pcID, cursor, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []contracts.DeviceEvent
	for rows.Next() {
		var e contracts.DeviceEvent
		var jobID string
		var payload []byte
		if err := rows.Scan(&e.ID, &e.PCID, &e.Type, &jobID, &payload, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.JobID = jobID
		if len(payload) > 0 {
			_ = json.Unmarshal(payload, &e.Payload)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Service) AckEvents(ctx context.Context, pcID string, cursor int64, now time.Time) error {
	if cursor < 0 {
		return apperr.New(apperr.CodeValidation, "cursor не может быть отрицательным", nil)
	}
	return db.RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE device_outbox_events SET acked_at=$2 WHERE pc_id=$1 AND id <= $3 AND acked_at IS NULL`, pcID, now, cursor)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE print_nodes SET last_sync_cursor=GREATEST(last_sync_cursor,$2), updated_at=$3 WHERE id=$1`, pcID, cursor, now)
		return err
	})
}

func (s *Service) Cursor(ctx context.Context, pcID string) (int64, error) {
	var c int64
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(MAX(id),0) FROM device_outbox_events WHERE pc_id=$1`, pcID).Scan(&c)
	return c, err
}

func nullStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
