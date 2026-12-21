// Package queue implements the PC-side print queue engine: enrollment,
// heartbeat/lease, REST sync, WebSocket hints, local SQLite queue/outbox,
// atomic document download, local expiry and printer synchronization.
package queue

import (
	"context"
	cryptoRand "crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	mathRand "math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"printsystem/contracts"
	"printsystem/desktop/service/internal/adapter"
	"printsystem/desktop/service/internal/apperr"
	"printsystem/desktop/service/internal/config"
	"printsystem/desktop/service/internal/serverclient"
	"printsystem/desktop/service/internal/store"
)

const AgentVersion = "1.0.0"

type Engine struct {
	paths   config.Paths
	store   *store.Store
	adapter adapter.PrinterAdapter
	log     *slog.Logger

	mu                       sync.RWMutex
	cfg                      config.Config
	client                   *serverclient.Client
	online                   bool
	leaseUntil               time.Time
	offset                   time.Duration
	heartbeatEvery           time.Duration
	lastHeartbeatAt          time.Time
	lastSyncAt               time.Time
	lastNetworkError         string
	cursor                   int64
	revoked                  bool
	heartbeatEveryFromServer time.Duration

	opMu      sync.Mutex // serializes job/outbox state transitions
	userMu    sync.Mutex // serializes operator IPC actions
	flushMu   sync.Mutex
	startAt   time.Time
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	wakeCh    chan struct{}
	printerCh chan struct{}
	printerMu sync.Mutex
}

func New(paths config.Paths, ad adapter.PrinterAdapter, log *slog.Logger) (*Engine, error) {
	if log == nil {
		log = slog.Default()
	}
	if err := os.MkdirAll(paths.FilesDir, 0o700); err != nil {
		return nil, fmt.Errorf("создать каталог файлов: %w", err)
	}
	st, err := store.Open(paths.DBPath)
	if err != nil {
		return nil, fmt.Errorf("открыть локальную БД: %w", err)
	}
	cfg, err := config.Load(paths.ConfigPath)
	if err != nil {
		st.Close()
		return nil, fmt.Errorf("прочитать конфигурацию: %w", err)
	}
	cfg = cfg.Normalized()
	e := &Engine{
		paths: paths, store: st, adapter: ad, log: log, cfg: cfg,
		heartbeatEvery: 15 * time.Second, startAt: time.Now(),
		wakeCh: make(chan struct{}, 1), printerCh: make(chan struct{}, 1),
	}
	if cfg.Enrolled() {
		e.client = serverclient.New(cfg.ServerURL, cfg.PCID, cfg.Credential)
	}
	if v, ok, _ := st.GetMeta("cursor"); ok {
		_, _ = fmt.Sscanf(v, "%d", &e.cursor)
	}
	if v, ok, _ := st.GetMeta("lease_until"); ok {
		if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
			e.leaseUntil = t
		}
	}
	if v, ok, _ := st.GetMeta("clock_offset_ns"); ok {
		var ns int64
		if _, err := fmt.Sscanf(v, "%d", &ns); err == nil {
			e.offset = time.Duration(ns)
		}
	}
	if v, ok, _ := st.GetMeta("heartbeat_interval"); ok {
		if d, err := time.ParseDuration(v); err == nil && d >= 5*time.Second && d <= 120*time.Second {
			e.heartbeatEvery = d
		}
	}
	return e, nil
}

func (e *Engine) Close() error {
	e.mu.Lock()
	cancel := e.cancel
	e.mu.Unlock()
	if cancel != nil {
		cancel()
		e.wg.Wait()
	}
	return e.store.Close()
}

func (e *Engine) Store() *store.Store             { return e.store }
func (e *Engine) Adapter() adapter.PrinterAdapter { return e.adapter }
func (e *Engine) Paths() config.Paths             { return e.paths }

// Start launches the background service loops. It is safe to call once.
func (e *Engine) Start(parent context.Context) {
	e.mu.Lock()
	if e.ctx != nil {
		e.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(parent)
	e.ctx, e.cancel = ctx, cancel
	e.mu.Unlock()

	e.wg.Add(5)
	go func() { defer e.wg.Done(); e.heartbeatLoop(ctx) }()
	go func() { defer e.wg.Done(); e.syncLoop(ctx) }()
	go func() { defer e.wg.Done(); e.wsLoop(ctx) }()
	go func() { defer e.wg.Done(); e.expiryLoop(ctx) }()
	go func() { defer e.wg.Done(); e.pollLoop(ctx) }()
	// Printers are refreshed asynchronously so startup does not block GUI.
	e.wg.Add(1)
	go func() { defer e.wg.Done(); e.printerLoop(ctx) }()
	e.wake()
	e.triggerPrinterRefresh()
}

func (e *Engine) wake() {
	select {
	case e.wakeCh <- struct{}{}:
	default:
	}
}

func (e *Engine) triggerPrinterRefresh() {
	select {
	case e.printerCh <- struct{}{}:
	default:
	}
}

func (e *Engine) snapshotConn() (cfg config.Config, client *serverclient.Client, online bool, leaseUntil time.Time, cursor int64) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.cfg, e.client, e.online, e.leaseUntil, e.cursor
}

func (e *Engine) effectiveNow() time.Time {
	e.mu.RLock()
	off := e.offset
	e.mu.RUnlock()
	return time.Now().UTC().Add(off)
}

func (e *Engine) leaseActive() bool {
	e.mu.RLock()
	until, off := e.leaseUntil, e.offset
	e.mu.RUnlock()
	return !until.IsZero() && time.Now().UTC().Add(off).Before(until)
}

func (e *Engine) connected() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.revoked || e.cfg.PCID == "" || e.cfg.Credential == "" {
		return false
	}
	return e.online && !e.leaseUntil.IsZero() && time.Now().UTC().Add(e.offset).Before(e.leaseUntil)
}

func (e *Engine) setNetworkFailure(err error) {
	msg := ""
	if err != nil {
		msg = safeErr(err)
	}
	e.mu.Lock()
	e.lastNetworkError = msg
	if isRevokedErr(err) {
		e.revoked = true
		e.online = false
	} else {
		e.online = false
	}
	e.mu.Unlock()
}

func isRevokedErr(err error) bool {
	var ae *serverclient.APIError
	if errors.As(err, &ae) {
		return ae.Code == "PC_REVOKED" || ae.Status == 401 || ae.Status == 403
	}
	return false
}

func safeErr(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

// StatusDTO is the local UI status snapshot.
type StatusDTO struct {
	Enrolled          bool       `json:"enrolled"`
	ServerURL         string     `json:"server_url,omitempty"`
	PCID              string     `json:"pc_id,omitempty"`
	DisplayName       string     `json:"display_name,omitempty"`
	Hostname          string     `json:"hostname,omitempty"`
	Platform          string     `json:"platform"`
	AgentVersion      string     `json:"agent_version"`
	Connected         bool       `json:"connected"`
	LeaseActive       bool       `json:"lease_active"`
	LeaseUntil        *time.Time `json:"lease_until,omitempty"`
	LastHeartbeatAt   *time.Time `json:"last_heartbeat_at,omitempty"`
	LastSyncAt        *time.Time `json:"last_sync_at,omitempty"`
	SyncCursor        int64      `json:"sync_cursor"`
	PendingEvents     int        `json:"pending_events"`
	Revoked           bool       `json:"revoked"`
	State             string     `json:"state"` // not_enrolled | revoked | online | offline
	LastError         string     `json:"last_error,omitempty"`
	HeartbeatInterval string     `json:"heartbeat_interval"`
}

func (e *Engine) Status() StatusDTO {
	e.mu.RLock()
	cfg := e.cfg
	online := e.online
	leaseUntil := e.leaseUntil
	offset := e.offset
	lastHB := e.lastHeartbeatAt
	lastSync := e.lastSyncAt
	cursor := e.cursor
	revoked := e.revoked
	lastErr := e.lastNetworkError
	hb := e.heartbeatEvery
	e.mu.RUnlock()
	pending, _ := e.store.CountPendingEvents()
	nowAdj := time.Now().UTC().Add(offset)
	leaseActive := !leaseUntil.IsZero() && nowAdj.Before(leaseUntil)
	connected := online && leaseActive && !revoked && cfg.Enrolled()
	st := StatusDTO{
		Enrolled: cfg.Enrolled(), ServerURL: cfg.ServerURL, PCID: cfg.PCID, DisplayName: cfg.DisplayName,
		Hostname: cfg.Hostname, Platform: runtime.GOOS, AgentVersion: AgentVersion,
		Connected: connected, LeaseActive: leaseActive, SyncCursor: cursor, PendingEvents: pending,
		Revoked: revoked, LastError: lastErr, HeartbeatInterval: hb.String(),
	}
	if !leaseUntil.IsZero() {
		t := leaseUntil
		st.LeaseUntil = &t
	}
	if !lastHB.IsZero() {
		t := lastHB
		st.LastHeartbeatAt = &t
	}
	if !lastSync.IsZero() {
		t := lastSync
		st.LastSyncAt = &t
	}
	switch {
	case !cfg.Enrolled():
		st.State = "not_enrolled"
	case revoked:
		st.State = "revoked"
	case connected:
		st.State = "online"
	default:
		st.State = "offline"
	}
	return st
}

func generateCredential() (string, error) {
	b := make([]byte, 32)
	if _, err := cryptoRand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func readOSRelease() string {
	if runtime.GOOS == "linux" {
		if b, err := os.ReadFile("/etc/os-release"); err == nil {
			for _, line := range strings.Split(string(b), "\n") {
				if strings.HasPrefix(line, "PRETTY_NAME=") {
					v := strings.TrimPrefix(line, "PRETTY_NAME=")
					v = strings.Trim(v, "\"")
					if v != "" {
						return v
					}
				}
			}
		}
		return "Linux"
	}
	return runtime.GOOS
}

// Enroll exchanges a one-time Telegram token for a PC identity and stores the
// generated device credential in a 0600 config file.
func (e *Engine) Enroll(ctx context.Context, serverURL, token, displayName string) (StatusDTO, error) {
	serverURL = strings.TrimRight(strings.TrimSpace(serverURL), "/")
	token = strings.TrimSpace(token)
	displayName = strings.TrimSpace(displayName)
	if serverURL == "" || token == "" {
		return StatusDTO{}, apperr.Validation("укажите адрес сервера и токен регистрации")
	}
	u, err := url.Parse(serverURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return StatusDTO{}, apperr.Validation("адрес сервера должен быть http:// или https:// URL")
	}
	if len(displayName) > 80 {
		return StatusDTO{}, apperr.Validation("имя ПК не должно превышать 80 символов")
	}
	e.mu.RLock()
	already := e.cfg.Enrolled()
	e.mu.RUnlock()
	if already {
		return StatusDTO{}, apperr.Validation("сервис уже зарегистрирован на сервере; для повторной регистрации удалите файл конфигурации")
	}
	hostname, _ := os.Hostname()
	if hostname == "" {
		hostname = "pc"
	}
	cred, err := generateCredential()
	if err != nil {
		return StatusDTO{}, err
	}
	client := serverclient.New(serverURL, "", "")
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	resp, err := client.Enroll(cctx, serverclient.EnrollRequest{
		Token: token, Platform: runtime.GOOS, Hostname: hostname, OSRelease: readOSRelease(),
		AgentVersion: AgentVersion, Credential: cred, DisplayName: displayName,
	})
	if err != nil {
		return StatusDTO{}, mapServerError(err)
	}
	if resp.PCID == "" || resp.Credential != "" {
		// Server returns credential only if it generated one; we always send ours.
		if resp.PCID == "" {
			return StatusDTO{}, apperr.New(apperr.CodeInternal, "сервер не вернул идентификатор ПК")
		}
		if resp.Credential != "" {
			cred = resp.Credential
		}
	}
	newCfg := config.Config{
		ServerURL: serverURL, PCID: resp.PCID, Credential: cred, Hostname: hostname, DisplayName: displayName,
	}
	if err := config.Save(e.paths.ConfigPath, newCfg); err != nil {
		return StatusDTO{}, fmt.Errorf("сохранить конфигурацию: %w", err)
	}
	client.SetCredentials(resp.PCID, cred)
	now := time.Now().UTC()
	offset := resp.ServerTime.Sub(now)
	lease := resp.LeaseUntil
	if lease.IsZero() {
		lease = resp.ServerTime.Add(45 * time.Second)
	}
	hb, _ := time.ParseDuration(resp.HeartbeatInterval)
	if hb < 5*time.Second || hb > 120*time.Second {
		hb = 15 * time.Second
	}
	e.mu.Lock()
	e.cfg = newCfg
	e.client = client
	e.online = true
	e.revoked = false
	e.leaseUntil = lease
	e.offset = offset
	e.heartbeatEvery = hb
	e.lastHeartbeatAt = now
	e.lastNetworkError = ""
	e.cursor = resp.SyncCursor
	if e.cursor == 0 {
		e.cursor = 0
	}
	e.mu.Unlock()
	_ = e.store.SetMeta("cursor", fmt.Sprint(resp.SyncCursor))
	_ = e.store.SetMeta("lease_until", lease.UTC().Format(time.RFC3339Nano))
	_ = e.store.SetMeta("clock_offset_ns", fmt.Sprint(int64(offset)))
	_ = e.store.SetMeta("heartbeat_interval", hb.String())
	e.wake()
	e.triggerPrinterRefresh()
	return e.Status(), nil
}

func mapServerError(err error) error {
	if err == nil {
		return nil
	}
	var ae *serverclient.APIError
	if errors.As(err, &ae) {
		switch ae.Code {
		case "PC_REVOKED":
			return apperr.New(apperr.CodePCRevoked, ae.Message)
		case "INVALID_TOKEN", "UNAUTHORIZED", "FORBIDDEN":
			return apperr.WithDetails("INVALID_TOKEN", ae.Message, ae.Details)
		case "VALIDATION_ERROR":
			return apperr.WithDetails(apperr.CodeValidation, ae.Message, ae.Details)
		case "REVISION_CONFLICT", "SYNC_CONFLICT", "OFFLINE_REVISION_CONFLICT":
			return apperr.WithDetails(apperr.CodeRevisionConflict, ae.Message, ae.Details)
		case "JOB_EXPIRED":
			return apperr.New(apperr.CodeJobExpired, ae.Message)
		case "JOB_TERMINAL":
			return apperr.New(apperr.CodeJobTerminal, ae.Message)
		case "PRINTER_UNAVAILABLE":
			return apperr.New(apperr.CodePrinterUnavailable, ae.Message)
		case "CAPABILITIES_STALE":
			return apperr.WithDetails(apperr.CodeCapabilitiesStale, ae.Message, ae.Details)
		case "ATTEMPT_ACTIVE":
			return apperr.New(apperr.CodeAttemptActive, ae.Message)
		case "NOT_FOUND":
			return apperr.New(apperr.CodeNotFound, ae.Message)
		default:
			return apperr.WithDetails(ae.Code, ae.Message, ae.Details)
		}
	}
	return apperr.New(apperr.CodePCUnavailable, "Сервер недоступен: "+safeErr(err))
}

func (e *Engine) heartbeatLoop(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		cfg, client, _, _, cursor := e.snapshotConn()
		e.mu.RLock()
		interval := e.heartbeatEvery
		e.mu.RUnlock()
		if cfg.Enrolled() && client != nil {
			hctx, cancel := context.WithTimeout(ctx, 12*time.Second)
			resp, err := client.Heartbeat(hctx, serverclient.HeartbeatRequest{
				AgentVersion: AgentVersion, OSRelease: readOSRelease(), LocalSyncCursor: cursor,
				ServiceStatus: "running", ClientTime: time.Now().UTC(),
			})
			cancel()
			if err != nil {
				e.setNetworkFailure(err)
				e.log.Warn("heartbeat failed", "error", safeErr(err))
			} else {
				now := time.Now().UTC()
				offset := resp.ServerTime.Sub(now)
				lease := resp.LeaseUntil
				if lease.IsZero() {
					lease = resp.ServerTime.Add(45 * time.Second)
				}
				if d, err := time.ParseDuration(resp.HeartbeatInterval); err == nil && d >= 5*time.Second && d <= 120*time.Second {
					interval = d
				}
				e.mu.Lock()
				e.online = true
				e.revoked = false
				e.leaseUntil = lease
				e.offset = offset
				e.heartbeatEvery = interval
				e.lastHeartbeatAt = now
				e.lastNetworkError = ""
				e.mu.Unlock()
				_ = e.store.SetMeta("lease_until", lease.UTC().Format(time.RFC3339Nano))
				_ = e.store.SetMeta("clock_offset_ns", fmt.Sprint(int64(offset)))
				_ = e.store.SetMeta("heartbeat_interval", interval.String())
				e.wake()
			}
			// Heartbeat flags may carry ws_connected etc.; schedule next tick.
			e.mu.RLock()
			interval = e.heartbeatEvery
			revoked := e.revoked
			e.mu.RUnlock()
			if revoked {
				timer.Reset(30 * time.Second)
				continue
			}
			if interval < 5*time.Second {
				interval = 5 * time.Second
			}
			timer.Reset(interval)
			continue
		}
		timer.Reset(2 * time.Second)
	}
}

func (e *Engine) syncLoop(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-e.wakeCh:
		case <-timer.C:
		}
		cfg, _, _, _, _ := e.snapshotConn()
		if cfg.Enrolled() {
			if err := e.syncOnce(ctx); err != nil {
				e.mu.Lock()
				if !isRevokedErr(err) && ctx.Err() == nil {
					e.lastNetworkError = safeErr(err)
				}
				e.mu.Unlock()
				e.log.Warn("sync failed", "error", safeErr(err))
			}
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(10 * time.Second)
	}
}

func (e *Engine) wsLoop(ctx context.Context) {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		cfg, client, _, _, _ := e.snapshotConn()
		if !cfg.Enrolled() || client == nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
			}
			continue
		}
		wctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		conn, err := client.ConnectWS(wctx)
		cancel()
		if err != nil {
			e.mu.Lock()
			if isRevokedErr(err) {
				e.revoked = true
				e.online = false
			}
			e.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-time.After(withJitter(backoff)):
			}
			backoff *= 2
			if backoff > 60*time.Second {
				backoff = 60 * time.Second
			}
			continue
		}
		backoff = time.Second
		e.wake()
		readCtx, readCancel := context.WithCancel(ctx)
		for {
			_, data, err := conn.Read(readCtx)
			if err != nil {
				break
			}
			var msg struct {
				Type  string `json:"type"`
				JobID string `json:"job_id"`
			}
			if json.Unmarshal(data, &msg) == nil {
				if msg.Type == "pc.revoked" {
					e.mu.Lock()
					e.revoked = true
					e.online = false
					e.mu.Unlock()
				}
				if msg.Type == contracts.EventPrinterRefresh {
					e.triggerPrinterRefresh()
				}
			}
			e.wake()
		}
		readCancel()
		_ = conn.CloseNow()
		select {
		case <-ctx.Done():
			return
		case <-time.After(withJitter(time.Second)):
		}
	}
}

func withJitter(d time.Duration) time.Duration {
	if d <= 0 {
		return time.Second
	}
	// +/- 20% jitter.
	factor := 0.8 + mathRand.Float64()*0.4
	return time.Duration(float64(d) * factor)
}

func (e *Engine) printerLoop(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	// Initial delay is handled by trigger from Start.
	for {
		select {
		case <-ctx.Done():
			return
		case <-e.printerCh:
			rctx, cancel := context.WithTimeout(ctx, 60*time.Second)
			if err := e.RefreshPrinters(rctx); err != nil {
				e.log.Warn("printer refresh failed", "error", safeErr(err))
			}
			cancel()
		case <-t.C:
			e.triggerPrinterRefresh()
		}
	}
}

func (e *Engine) expiryLoop(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.enforceLocalExpiry()
		}
	}
}

func (e *Engine) syncOnce(ctx context.Context) error {
	if err := e.flushOutbox(ctx); err != nil {
		return err
	}
	if err := e.pullSync(ctx); err != nil {
		return err
	}
	_ = e.pushPrintersIfNeeded(ctx)
	return nil
}

// flushOutbox sends pending local events in order, waiting for attempt_started
// results before attempt_status events that depend on the server attempt ID.
func (e *Engine) flushOutbox(ctx context.Context) error {
	e.flushMu.Lock()
	defer e.flushMu.Unlock()

	e.opMu.Lock()
	defer e.opMu.Unlock()

	cfg, client, _, _, _ := e.snapshotConn()
	if !cfg.Enrolled() || client == nil {
		return nil
	}
	pending, err := e.store.ListPendingEvents(200)
	if err != nil {
		return err
	}
	var batch []store.OutboxEvent
	var apiEvents []contracts.LocalOutboxEvent
	blockedUnresolved := false
	for _, ev := range pending {
		lj, ok, _ := e.store.GetJob(ev.JobID)
		if ok && lj.SyncConflict {
			continue
		}
		apiEv, ok, err := e.toAPIEventLocked(ev, &blockedUnresolved)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		batch = append(batch, ev)
		apiEvents = append(apiEvents, apiEv)
		if len(batch) >= 100 {
			break
		}
	}
	if len(batch) == 0 {
		if blockedUnresolved {
			// A status event exists without its start event: flag it rather
			// than resending forever.
			for _, ev := range pending {
				if ev.EventType == contracts.LocalEventAttemptStatus && ev.LocalAttemptID != "" {
					a, ok, _ := e.store.GetAttempt(ev.LocalAttemptID)
					if ok && a.ServerAttemptID == "" {
						ev.Status = "error"
						ev.LastError = "связанное событие запуска попытки не подтверждено сервером"
						_ = e.store.UpdateEvent(ev)
					}
				}
			}
		}
		return nil
	}
	sctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	resp, err := client.SendEvents(sctx, apiEvents)
	cancel()
	if err != nil {
		e.setNetworkFailure(err)
		return err
	}
	byID := map[string]serverclient.BatchResult{}
	for _, r := range resp.Results {
		byID[r.EventID] = r
	}
	for _, ev := range batch {
		res, ok := byID[ev.EventID]
		if !ok {
			res = serverclient.BatchResult{EventID: ev.EventID, Status: "error", Code: "MISSING_RESULT", Message: "сервер не вернул результат события"}
		}
		status := res.Status
		switch {
		case status == "accepted" || strings.HasPrefix(status, "duplicate_accepted") || status == "duplicate":
			ev.Status = "done"
			ev.LastError = ""
			e.applyAcceptedAttemptLocked(&ev, res)
			_ = e.store.UpdateEvent(ev)
			if res.Job != nil {
				hasPending, _ := e.store.HasPendingEventsForJob(ev.JobID)
				if !hasPending {
					e.applyServerJobLocked(*res.Job, false)
					if ev.EventType == contracts.LocalEventReceived {
						if lj, ok, _ := e.store.GetJob(ev.JobID); ok {
							lj.ReceivedAcked = true
							_ = e.store.SaveJob(lj)
						}
					}
				}
			}
			if res.AttemptID != "" {
				if a, ok, _ := e.store.GetAttempt(ev.LocalAttemptID); ok {
					a.ServerAttemptID = res.AttemptID
					a.Synced = true
					_ = e.store.SaveAttempt(a)
				}
			}
		case status == "duplicate_conflict" || status == "conflict":
			ev.Status = "conflict"
			ev.LastError = res.Message
			ev.Result = map[string]any{"code": res.Code, "message": res.Message, "conflict": res.Conflict}
			_ = e.store.UpdateEvent(ev)
			e.applyConflictLocked(ev, res)
		default:
			ev.Status = "error"
			ev.LastError = res.Message
			if ev.LastError == "" {
				ev.LastError = res.Code
			}
			ev.Result = map[string]any{"code": res.Code, "message": res.Message, "conflict": res.Conflict}
			_ = e.store.UpdateEvent(ev)
			if res.Job != nil {
				hasPending, _ := e.store.HasPendingEventsForJob(ev.JobID)
				if !hasPending {
					e.applyServerJobLocked(*res.Job, false)
				}
			}
			// A validation error on an expired event is final; server retention
			// loop will finish expiry independently.
		}
	}
	e.wake()
	return nil
}

func (e *Engine) applyAcceptedAttemptLocked(ev *store.OutboxEvent, res serverclient.BatchResult) {
	if ev.EventType == contracts.LocalEventAttemptStarted && res.AttemptID != "" {
		if a, ok, _ := e.store.GetAttempt(ev.LocalAttemptID); ok {
			a.ServerAttemptID = res.AttemptID
			a.Synced = true
			_ = e.store.SaveAttempt(a)
		}
	}
	if ev.EventType == contracts.LocalEventAttemptStatus {
		if a, ok, _ := e.store.GetAttempt(ev.LocalAttemptID); ok {
			a.Synced = true
			_ = e.store.SaveAttempt(a)
		}
	}
}

func (e *Engine) toAPIEventLocked(ev store.OutboxEvent, blocked *bool) (contracts.LocalOutboxEvent, bool, error) {
	payload := map[string]any{}
	for k, v := range ev.Payload {
		payload[k] = v
	}
	if ev.EventType == contracts.LocalEventAttemptStatus && ev.LocalAttemptID != "" {
		a, ok, err := e.store.GetAttempt(ev.LocalAttemptID)
		if err != nil {
			return contracts.LocalOutboxEvent{}, false, err
		}
		if !ok || a.ServerAttemptID == "" {
			*blocked = true
			return contracts.LocalOutboxEvent{}, false, nil
		}
		payload["attempt_id"] = a.ServerAttemptID
	}
	if ev.EventType == contracts.LocalEventAttemptStarted && ev.IdempotencyKey == "" {
		if a, ok, _ := e.store.GetAttempt(ev.LocalAttemptID); ok {
			ev.IdempotencyKey = a.IdempotencyKey
		}
	}
	return contracts.LocalOutboxEvent{
		EventID: ev.EventID, IdempotencyKey: ev.IdempotencyKey, JobID: ev.JobID,
		EventType: ev.EventType, OccurredAt: ev.OccurredAt, Revision: ev.Revision,
		BaseRevision: ev.BaseRevision, Payload: payload,
	}, true, nil
}

type conflictDetails struct {
	Code            string                   `json:"code"`
	Message         string                   `json:"message"`
	ServerRevision  int64                    `json:"server_revision"`
	BaseRevision    int64                    `json:"base_revision"`
	ServerSettings  *contracts.PrintSettings `json:"server_settings"`
	LocalSettings   *contracts.PrintSettings `json:"local_settings"`
	ServerPrinterID *string                  `json:"server_printer_id"`
	LocalPrinterID  *string                  `json:"local_printer_id"`
	ServerOwner     contracts.SettingsOwner  `json:"server_owner"`
}

func (e *Engine) applyConflictLocked(ev store.OutboxEvent, res serverclient.BatchResult) {
	lj, ok, err := e.store.GetJob(ev.JobID)
	if err != nil || !ok {
		return
	}
	raw, _ := json.Marshal(res.Conflict)
	var cd conflictDetails
	_ = json.Unmarshal(raw, &cd)
	code := res.Code
	if code == "" {
		code = cd.Code
	}
	msg := res.Message
	if msg == "" {
		msg = cd.Message
	}
	lj.LastError = msg
	if code == "OFFLINE_REVISION_CONFLICT" || code == "REVISION_CONFLICT" || code == "SYNC_CONFLICT" {
		lj.SyncConflict = true
		lj.Job.SyncConflict = true
		ci := &store.ConflictInfo{
			Code: code, Message: msg, BaseRevision: cd.BaseRevision, ServerRevision: cd.ServerRevision,
			ServerSettings: cd.ServerSettings, LocalSettings: cd.LocalSettings,
			ServerPrinterID: cd.ServerPrinterID, LocalPrinterID: cd.LocalPrinterID,
			ServerOwner: cd.ServerOwner, DetectedAt: time.Now().UTC(),
		}
		// Conflict payload from Claim may contain job; attempt to fill owner/printer.
		if ci.ServerOwner == "" {
			if raw, ok := res.Conflict["server_owner"]; ok {
				if s, ok := raw.(string); ok {
					ci.ServerOwner = contracts.SettingsOwner(s)
				}
			}
		}
		if ci.LocalSettings == nil && lj.LocalSettings != nil {
			ci.LocalSettings = lj.LocalSettings
		}
		if ci.LocalSettings == nil {
			s := cloneSettings(lj.Job.Settings)
			ci.LocalSettings = &s
		}
		if ci.ServerSettings == nil && res.Job != nil {
			s := cloneSettings(res.Job.Settings)
			ci.ServerSettings = &s
		}
		if ci.ServerRevision == 0 && res.Job != nil {
			ci.ServerRevision = res.Job.Revision
		}
		if ci.ServerRevision == 0 && res.Conflict != nil {
			if f, ok := asFloat(res.Conflict["server_revision"]); ok {
				ci.ServerRevision = int64(f)
			}
		}
		if ci.BaseRevision == 0 {
			ci.BaseRevision = ev.BaseRevision
		}
		lj.Conflict = ci
		if res.Job != nil {
			// Keep server metadata in Job while preserving local editable snapshot.
			lj.Job.ExpiresAt = res.Job.ExpiresAt
		}
		_ = e.store.MarkPendingJobEvents(ev.JobID, "conflict", "ожидает сверки после конфликта ревизий")
		_ = e.store.AppendLog("sync_conflict", ev.JobID)
		e.log.Warn("offline revision conflict", "job_id", ev.JobID, "code", code, "server_revision", ci.ServerRevision, "base_revision", ci.BaseRevision)
	} else {
		// Non-revision conflict (stale capabilities, terminal etc.): keep event
		// recorded as conflict/error for diagnostics but do not retry blindly.
		_ = e.store.MarkPendingJobEvents(ev.JobID, "conflict", msg)
		if code == "JOB_EXPIRED" || code == "JOB_TERMINAL" || code == "CONTROL_ALREADY_TRANSFERRED" {
			if res.Job != nil {
				e.applyServerJobLocked(*res.Job, false)
				return
			}
		}
	}
	_ = e.store.SaveJob(lj)
}

func asFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}

func (e *Engine) pullSync(ctx context.Context) error {
	cfg, client, _, _, cursor := e.snapshotConn()
	if !cfg.Enrolled() || client == nil {
		return nil
	}
	sctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	resp, err := client.Sync(sctx, cursor)
	cancel()
	if err != nil {
		e.setNetworkFailure(err)
		return err
	}

	var fetchIDs []string
	e.opMu.Lock()
	for _, ev := range resp.Events {
		switch ev.Type {
		case contracts.EventJobDeleted, contracts.EventJobExpired:
			if ev.JobID != "" {
				fetchIDs = append(fetchIDs, ev.JobID)
			}
		case contracts.EventPCRevoked:
			e.mu.Lock()
			e.revoked = true
			e.online = false
			e.mu.Unlock()
		case contracts.EventPrinterRefresh:
			e.triggerPrinterRefresh()
		}
	}
	active := map[string]bool{}
	for _, sj := range resp.Jobs {
		active[sj.ID] = true
		e.applyServerJobLocked(sj, true)
	}
	// Keep cursor only after events and jobs have been committed locally.
	_ = e.store.SetMeta("cursor", fmt.Sprint(resp.Cursor))
	e.mu.Lock()
	e.cursor = resp.Cursor
	e.lastSyncAt = time.Now().UTC()
	e.lastNetworkError = ""
	if !e.revoked {
		e.online = true
	}
	e.mu.Unlock()
	e.opMu.Unlock()

	// Apply deletions/expirations referenced only by events.
	for _, id := range uniqueStrings(fetchIDs) {
		jctx, jcancel := context.WithTimeout(ctx, 15*time.Second)
		sj, err := client.GetJob(jctx, id)
		jcancel()
		if err != nil {
			var ae *serverclient.APIError
			if errors.As(err, &ae) && ae.Code == "NOT_FOUND" {
				e.opMu.Lock()
				if lj, ok, _ := e.store.GetJob(id); ok {
					lj.LocalDeleted = true
					lj.Downloaded = false
					removeFile(lj.PDFPath)
					lj.PDFPath = ""
					_ = e.store.SaveJob(lj)
				}
				e.opMu.Unlock()
			}
			continue
		}
		e.opMu.Lock()
		e.applyServerJobLocked(sj, false)
		e.opMu.Unlock()
	}

	// Download missing active documents. Content download happens outside the
	// master lock; each commit is atomic and SHA-256 verified.
	e.opMu.Lock()
	jobs, _ := e.store.ListJobs()
	var toDownload []string
	now := e.effectiveNow()
	for _, lj := range jobs {
		if lj.LocalDeleted || isTerminal(lj.Status) || !lj.ExpiresAt.IsZero() && !now.Before(lj.ExpiresAt) {
			continue
		}
		if lj.PDFPath != "" && lj.Downloaded {
			continue
		}
		if lj.Status == contracts.JobQueued || lj.Status == contracts.JobReceived || lj.Status == contracts.JobFailed {
			toDownload = append(toDownload, lj.Job.ID)
		}
	}
	e.opMu.Unlock()
	for _, id := range toDownload {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := e.downloadJobContent(ctx, id); err != nil {
			e.log.Warn("download failed", "job_id", id, "error", safeErr(err))
			e.opMu.Lock()
			if lj, ok, _ := e.store.GetJob(id); ok {
				lj.LastError = "Не удалось загрузить документ: " + safeErr(err)
				_ = e.store.SaveJob(lj)
			}
			e.opMu.Unlock()
		}
	}
	// Inform server that the local cursor advanced (heartbeat also carries it).
	return nil
}

func uniqueStrings(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func isTerminal(s contracts.JobStatus) bool {
	switch s {
	case contracts.JobCompleted, contracts.JobCancelled, contracts.JobDeletedOnPC, contracts.JobExpired:
		return true
	}
	return false
}

// applyServerJobLocked merges a server snapshot into the local durable queue.
// If local offline changes are still pending, local optimistic revision/owner/
// settings are preserved until the outbox is accepted.
func (e *Engine) applyServerJobLocked(sj contracts.Job, preserve bool) {
	sj.Settings = normalizeSettings(sj.Settings)
	lj, ok, err := e.store.GetJob(sj.ID)
	if err != nil {
		e.log.Error("read local job", "job_id", sj.ID, "error", safeErr(err))
		return
	}
	if !ok {
		lj = store.LocalJob{
			Job: sj, Revision: sj.Revision, SettingsOwner: sj.SettingsOwner, Status: sj.Status,
			PrinterID: sj.PrinterID, ExpiresAt: sj.ExpiresAt, CreatedAt: sj.CreatedAt,
			PDFSHA256: sj.PDFSHA256, UpdatedAt: time.Now().UTC(),
		}
		sj.SyncConflict = sj.SyncConflict
		lj.Job = sj
		if sj.SyncConflict {
			lj.SyncConflict = true
		}
		_ = e.store.SaveJob(lj)
		_ = e.store.AppendLog("job_new", sj.ID)
		return
	}
	if lj.SyncConflict {
		// Keep the local snapshot until the operator explicitly reconciles.
		lj.Job = sj
		lj.Job.Settings = normalizeSettings(chosenSettings(lj))
		lj.Job.PrinterID = lj.PrinterID
		lj.Job.Revision = lj.Revision
		lj.Job.SettingsOwner = lj.SettingsOwner
		lj.Job.Status = lj.Status
		lj.Job.SyncConflict = true
		lj.ExpiresAt = sj.ExpiresAt
		_ = e.store.SaveJob(lj)
		return
	}
	if preserve {
		hasPending, _ := e.store.HasPendingEventsForJob(sj.ID)
		if hasPending {
			lj.ExpiresAt = sj.ExpiresAt
			lj.Job.ExpiresAt = sj.ExpiresAt
			_ = e.store.SaveJob(lj)
			return
		}
	}
	// Preserve local-only file/attempt fields.
	oldStatus, oldOwner := lj.Status, lj.SettingsOwner
	pdfPath, downloaded, receivedAcked, receivedAt := lj.PDFPath, lj.Downloaded, lj.ReceivedAcked, lj.ReceivedAt
	attemptCount, activeAttempt := lj.AttemptCount, lj.ActiveAttempt
	lj.Job = sj
	lj.Revision = sj.Revision
	lj.SettingsOwner = sj.SettingsOwner
	lj.Status = sj.Status
	lj.PrinterID = sj.PrinterID
	lj.ExpiresAt = sj.ExpiresAt
	lj.PDFSHA256 = sj.PDFSHA256
	lj.SyncConflict = sj.SyncConflict
	if sj.SyncConflict {
		if lj.Conflict == nil {
			lj.Conflict = &store.ConflictInfo{Code: "SYNC_CONFLICT", Message: "Обнаружен конфликт офлайн-ревизий. Требуется сверка настроек на ПК.", ServerRevision: sj.Revision, DetectedAt: time.Now().UTC()}
		}
	} else {
		lj.Conflict = nil
		lj.LocalSettings = nil
		lj.Job.Settings = sj.Settings
	}
	lj.PDFPath, lj.Downloaded, lj.ReceivedAcked, lj.ReceivedAt = pdfPath, downloaded, receivedAcked, receivedAt
	lj.AttemptCount, lj.ActiveAttempt = attemptCount, activeAttempt
	if lj.Status == contracts.JobReceived && sj.Revision > 0 && lj.PDFPath != "" {
		// locally received and acknowledged snapshot
	}
	if isTerminal(lj.Status) {
		if lj.PDFPath != "" {
			removeFile(lj.PDFPath)
		}
		lj.PDFPath = ""
		lj.Downloaded = false
		lj.ActiveAttempt = ""
		if lj.Status == contracts.JobDeletedOnPC || lj.Status == contracts.JobExpired {
			lj.LocalDeleted = true
		}
	}
	if lj.Status == contracts.JobCompleted || lj.Status == contracts.JobDeletedOnPC || lj.Status == contracts.JobExpired || lj.Status == contracts.JobCancelled {
		lj.LastError = ""
	}
	_ = e.store.SaveJob(lj)
	if oldStatus != lj.Status || oldOwner != lj.SettingsOwner {
		_ = e.store.AppendLog("job_updated", lj.Job.ID)
	}
}

func chosenSettings(lj store.LocalJob) contracts.PrintSettings {
	if lj.LocalSettings != nil {
		return *lj.LocalSettings
	}
	return lj.Job.Settings
}

func normalizeSettings(s contracts.PrintSettings) contracts.PrintSettings {
	if s.VendorOptions == nil {
		s.VendorOptions = map[string]any{}
	}
	if s.Pages.Ranges == nil {
		s.Pages.Ranges = []contracts.PageRange{}
	}
	if s.Pages.Mode == "" {
		s.Pages.Mode = "all"
	}
	return s
}

func cloneSettings(s contracts.PrintSettings) contracts.PrintSettings {
	s = normalizeSettings(s)
	b, _ := json.Marshal(s)
	var out contracts.PrintSettings
	_ = json.Unmarshal(b, &out)
	return normalizeSettings(out)
}

func safeFilename(id string) string {
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		sum := sha256.Sum256([]byte(id))
		return "job-" + hex.EncodeToString(sum[:16]) + ".pdf"
	}
	if id == "" {
		return "job-empty.pdf"
	}
	return id + ".pdf"
}

func removeFile(path string) {
	if path != "" {
		_ = os.Remove(path)
	}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (e *Engine) writeFileAtomic(jobID string, data []byte) (string, error) {
	if err := os.MkdirAll(e.paths.FilesDir, 0o700); err != nil {
		return "", err
	}
	dir := e.paths.FilesDir
	tmp, err := os.CreateTemp(dir, ".download-*.tmp")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return "", err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	final := filepath.Join(dir, safeFilename(jobID))
	if err := os.Rename(tmpName, final); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return final, nil
}

// downloadJobContent downloads the normalized PDF, verifies SHA-256, fsyncs
// and atomically renames it, and only then commits/ACKs receipt.
func (e *Engine) downloadJobContent(ctx context.Context, jobID string) error {
	cfg, client, _, _, _ := e.snapshotConn()
	if !cfg.Enrolled() || client == nil {
		return apperr.New(apperr.CodeNotEnrolled, "сервис не зарегистрирован")
	}
	e.opMu.Lock()
	lj, ok, err := e.store.GetJob(jobID)
	if err != nil || !ok {
		e.opMu.Unlock()
		return err
	}
	if lj.LocalDeleted || isTerminal(lj.Status) || (!lj.ExpiresAt.IsZero() && !e.effectiveNow().Before(lj.ExpiresAt)) {
		e.opMu.Unlock()
		return nil
	}
	if lj.Downloaded && lj.PDFPath != "" {
		if _, err := os.Stat(lj.PDFPath); err == nil {
			e.opMu.Unlock()
			return nil
		}
	}
	expectedSHA := lj.PDFSHA256
	e.opMu.Unlock()

	dlCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	data, headerSHA, err := client.DownloadContent(dlCtx, jobID)
	cancel()
	if err != nil {
		e.setNetworkFailure(err)
		return err
	}
	if len(data) == 0 {
		return errors.New("сервер вернул пустой PDF")
	}
	computed := sha256Hex(data)
	if expectedSHA != "" && computed != expectedSHA {
		return fmt.Errorf("SHA-256 документа не совпадает")
	}
	if headerSHA != "" && expectedSHA != "" && headerSHA != expectedSHA {
		return fmt.Errorf("серверный SHA-256 документа не совпадает")
	}
	path, err := e.writeFileAtomic(jobID, data)
	if err != nil {
		return err
	}

	e.opMu.Lock()
	lj, ok, err = e.store.GetJob(jobID)
	if err != nil || !ok {
		e.opMu.Unlock()
		removeFile(path)
		return err
	}
	if lj.LocalDeleted || isTerminal(lj.Status) {
		e.opMu.Unlock()
		removeFile(path)
		return nil
	}
	now := time.Now().UTC()
	lj.PDFPath = path
	lj.PDFSHA256 = computed
	lj.Downloaded = true
	if lj.ReceivedAt == nil {
		lj.ReceivedAt = &now
	}
	if lj.Status == contracts.JobQueued {
		// Local commit is durable before any ACK is attempted.
		lj.Status = contracts.JobReceived
		lj.Job.Status = contracts.JobReceived
		oldRev := lj.Revision
		if err := e.store.SaveJob(lj); err != nil {
			e.opMu.Unlock()
			removeFile(path)
			return err
		}
		// Try direct ACK while still holding opMu to avoid concurrent state
		// mutations; network timeout is bounded.
		ackBody := map[string]any{
			"idempotency_key": "download-" + jobID, "revision": oldRev,
			"pdf_sha256": computed, "local_storage_confirmed": true,
		}
		ackCtx, acancel := context.WithTimeout(ctx, 20*time.Second)
		sj, aerr := client.MarkReceived(ackCtx, jobID, ackBody)
		acancel()
		if aerr == nil {
			lj, ok, _ = e.store.GetJob(jobID)
			if ok {
				lj.ReceivedAcked = true
			}
			// Save acknowledged flag before applying server job (which keeps it).
			if ok {
				_ = e.store.SaveJob(lj)
			}
			e.applyServerJobLocked(sj, false)
			if lj2, ok, _ := e.store.GetJob(jobID); ok {
				lj2.ReceivedAcked = true
				lj2.Status = contracts.JobReceived
				lj2.Job.Status = contracts.JobReceived
				_ = e.store.SaveJob(lj2)
			}
			e.opMu.Unlock()
			return nil
		}
		// If server revision advanced concurrently, fetch fresh job and retry
		// the idempotent ACK once.
		var ae *serverclient.APIError
		if errors.As(aerr, &ae) && ae.Code == "REVISION_CONFLICT" {
			gctx, gcancel := context.WithTimeout(ctx, 15*time.Second)
			fresh, gerr := client.GetJob(gctx, jobID)
			gcancel()
			if gerr == nil && fresh.Status == contracts.JobQueued {
				retryBody := map[string]any{
					"idempotency_key": "download-" + jobID, "revision": fresh.Revision,
					"pdf_sha256": fresh.PDFSHA256, "local_storage_confirmed": true,
				}
				rctx, rcancel := context.WithTimeout(ctx, 20*time.Second)
				sj, rerr := client.MarkReceived(rctx, jobID, retryBody)
				rcancel()
				if rerr == nil {
					aerr = nil
					lj, ok, _ = e.store.GetJob(jobID)
					if ok {
						lj.ReceivedAcked = true
						_ = e.store.SaveJob(lj)
					}
					e.applyServerJobLocked(sj, false)
					if lj2, ok, _ := e.store.GetJob(jobID); ok {
						lj2.ReceivedAcked = true
						lj2.Status = contracts.JobReceived
						lj2.Job.Status = contracts.JobReceived
						_ = e.store.SaveJob(lj2)
					}
					e.opMu.Unlock()
					return nil
				}
				aerr = rerr
			} else if gerr == nil {
				e.applyServerJobLocked(fresh, false)
				e.opMu.Unlock()
				return nil
			}
		}
		// Queue the ACK event durably; local status is already received.
		lj, ok, _ = e.store.GetJob(jobID)
		if ok {
			lj.Status = contracts.JobReceived
			lj.Job.Status = contracts.JobReceived
			lj.Revision = oldRev + 1
			lj.ReceivedAcked = false
			lj.LastError = ""
			if aerr != nil && !isNetworkErr(aerr) {
				lj.LastError = "Подтверждение получения будет отправлено при синхронизации: " + safeErr(aerr)
			}
			_ = e.store.SaveJob(lj)
			ev := store.OutboxEvent{
				EventID: uuid.NewString(), IdempotencyKey: uuid.NewString(), JobID: jobID,
				EventType: contracts.LocalEventReceived, OccurredAt: now, Revision: oldRev, BaseRevision: oldRev,
				Payload:   map[string]any{"pdf_sha256": computed, "local_storage_confirmed": true},
				CreatedAt: now,
			}
			_ = e.store.EnqueueEvent(ev)
		}
		e.opMu.Unlock()
		e.wake()
		return nil
	}
	// Already queued->received on server (e.g. recovered after restart).
	_ = e.store.SaveJob(lj)
	e.opMu.Unlock()
	return nil
}

func isNetworkErr(err error) bool {
	var ae *serverclient.APIError
	return !errors.As(err, &ae)
}

func (e *Engine) enforceLocalExpiry() {
	e.flushMu.Lock()
	defer e.flushMu.Unlock()
	e.opMu.Lock()
	defer e.opMu.Unlock()
	jobs, err := e.store.ListJobs()
	if err != nil {
		return
	}
	now := e.effectiveNow()
	for _, lj := range jobs {
		if isTerminal(lj.Status) || lj.Status == contracts.JobPrinting {
			continue
		}
		if lj.Job.ID == "" || lj.ExpiresAt.IsZero() || now.Before(lj.ExpiresAt) {
			continue
		}
		if lj.ActiveAttempt != "" {
			continue
		}
		oldRev := lj.Revision
		if lj.PDFPath != "" {
			removeFile(lj.PDFPath)
		}
		lj.PDFPath = ""
		lj.Downloaded = false
		lj.LocalDeleted = true
		lj.Status = contracts.JobExpired
		lj.Job.Status = contracts.JobExpired
		lj.Revision = oldRev + 1
		lj.Job.Revision = lj.Revision
		lj.ExpiresAt = lj.ExpiresAt
		lj.ActiveAttempt = ""
		_ = e.store.SaveJob(lj)
		ev := store.OutboxEvent{
			EventID: uuid.NewString(), IdempotencyKey: uuid.NewString(), JobID: lj.Job.ID,
			EventType: contracts.LocalEventExpiry, OccurredAt: time.Now().UTC(), Revision: oldRev, BaseRevision: oldRev,
			Payload: map[string]any{"reason": "expired_offline"}, CreatedAt: time.Now().UTC(),
		}
		_ = e.store.EnqueueEvent(ev)
		_ = e.store.AppendLog("job_expired", lj.Job.ID)
		e.log.Info("job expired locally", "job_id", lj.Job.ID)
	}
}

// uploadFileInfo helper for diagnostics (never logs document content).
func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

var (
	_ = io.Copy
	_ = fileExists
)
