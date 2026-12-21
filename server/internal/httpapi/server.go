// Package httpapi exposes the Mini App REST API, PC device API, WebSocket
// notifications and the built Mini App static files.
package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"printsystem/contracts"
	"printsystem/server/internal/apperr"
	"printsystem/server/internal/auth"
	"printsystem/server/internal/config"
	"printsystem/server/internal/devices"
	"printsystem/server/internal/jobs"
	"printsystem/server/internal/printers"
	"printsystem/server/internal/storage"
	"printsystem/server/internal/telegramoutbox"
)

type Server struct {
	cfg      config.Config
	log      *slog.Logger
	pool     *pgxpool.Pool
	store    *storage.Store
	tokens   *auth.TokenManager
	users    *auth.Service
	devices  *devices.Service
	printers *printers.Service
	jobs     *jobs.Service
	outbox   *telegramoutbox.Outbox
	hub      *Hub
	mux      *http.ServeMux
}

type Deps struct {
	Config   config.Config
	Log      *slog.Logger
	Pool     *pgxpool.Pool
	Store    *storage.Store
	Tokens   *auth.TokenManager
	Users    *auth.Service
	Devices  *devices.Service
	Printers *printers.Service
	Jobs     *jobs.Service
	Outbox   *telegramoutbox.Outbox
	Hub      *Hub
}

func New(d Deps) *Server {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	s := &Server{
		cfg: d.Config, log: d.Log, pool: d.Pool, store: d.Store, tokens: d.Tokens, users: d.Users,
		devices: d.Devices, printers: d.Printers, jobs: d.Jobs, outbox: d.Outbox, hub: d.Hub,
		mux: http.NewServeMux(),
	}
	s.routes()
	return s
}

func (s *Server) Handler() http.Handler {
	return s.recoverMiddleware(s.requestLogMiddleware(s.mux))
}

type ctxKey int

const (
	ctxKeyRequestID ctxKey = iota
	ctxKeyUserID
	ctxKeyPCID
)

func requestID(r *http.Request) string {
	if v, ok := r.Context().Value(ctxKeyRequestID).(string); ok {
		return v
	}
	return ""
}

func (s *Server) recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				s.log.Error("panic in http handler", "panic", fmt.Sprint(rec), "stack", string(debug.Stack()), "request_id", requestID(r))
				writeError(w, r, apperr.New(apperr.CodeInternal, "внутренняя ошибка сервера", nil))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := w.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, fmt.Errorf("response writer does not support hijacking")
}

func (s *Server) requestLogMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := uuid.NewString()
		r = r.WithContext(context.WithValue(r.Context(), ctxKeyRequestID, id))
		w.Header().Set("X-Request-ID", id)
		sw := &statusWriter{ResponseWriter: w, status: 200}
		start := time.Now()
		next.ServeHTTP(sw, r)
		attrs := []any{
			"request_id", id, "method", r.Method, "path", r.URL.Path, "status", sw.status,
			"duration_ms", time.Since(start).Milliseconds(),
		}
		if uid, ok := r.Context().Value(ctxKeyUserID).(int64); ok {
			attrs = append(attrs, "telegram_id", uid)
		}
		if pc, ok := r.Context().Value(ctxKeyPCID).(string); ok {
			attrs = append(attrs, "pc_id", pc)
		}
		s.log.Info("http request", attrs...)
	})
}

type errorBody struct {
	Error struct {
		Code      string         `json:"code"`
		Message   string         `json:"message"`
		Details   map[string]any `json:"details"`
		RequestID string         `json:"request_id"`
	} `json:"error"`
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	status, code, msg, details := apperr.Status(err)
	if details == nil {
		details = map[string]any{}
	}
	var eb errorBody
	eb.Error.Code = code
	eb.Error.Message = msg
	eb.Error.Details = details
	eb.Error.RequestID = requestID(r)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(eb)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func decodeJSON(r *http.Request, dst any) error {
	if r.Body == nil {
		return apperr.New(apperr.CodeValidation, "пустое тело запроса", nil)
	}
	ct := r.Header.Get("Content-Type")
	if ct != "" && !strings.HasPrefix(ct, "application/json") {
		return apperr.New(apperr.CodeValidation, "ожидается application/json", nil)
	}
	r.Body = http.MaxBytesReader(nil, r.Body, 2<<20)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return apperr.New(apperr.CodeValidation, "некорректный JSON: "+err.Error(), nil)
	}
	return nil
}

func (s *Server) routes() {
	mux := s.mux
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", s.handleReady)

	// Static Mini App
	miniDir := s.cfg.Server.MiniAppDir
	if miniDir != "" {
		mux.Handle("GET /miniapp/", http.StripPrefix("/miniapp/", s.spaHandler(miniDir)))
		if _, err := os.Stat(filepath.Join(miniDir, "index.html")); err != nil {
			s.log.Warn("Mini App build is missing; /miniapp/ will return 404", "dir", miniDir)
		}
	}
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/miniapp/", http.StatusFound)
	})

	// Mini App API
	mux.HandleFunc("POST /api/v1/miniapp/auth", s.handleMiniAppAuth)
	mux.HandleFunc("GET /api/v1/miniapp/printers", s.requireUser(s.handleMiniAppPrinters))
	mux.HandleFunc("GET /api/v1/miniapp/jobs", s.requireUser(s.handleMiniAppListJobs))
	mux.HandleFunc("GET /api/v1/miniapp/jobs/{job_id}", s.requireUser(s.handleMiniAppGetJob))
	mux.HandleFunc("GET /api/v1/miniapp/jobs/{job_id}/preview", s.requireUser(s.handleMiniAppPreview))
	mux.HandleFunc("PUT /api/v1/miniapp/jobs/{job_id}/settings", s.requireUser(s.handleMiniAppUpdateSettings))
	mux.HandleFunc("POST /api/v1/miniapp/jobs/{job_id}/confirm", s.requireUser(s.handleMiniAppConfirm))
	mux.HandleFunc("DELETE /api/v1/miniapp/jobs/{job_id}", s.requireUser(s.handleMiniAppDeleteJob))

	// Device API
	mux.HandleFunc("POST /api/v1/device/enroll", s.handleDeviceEnroll)
	mux.HandleFunc("GET /api/v1/device/ws", s.requireDevice(s.handleDeviceWS))
	mux.HandleFunc("POST /api/v1/device/heartbeat", s.requireDevice(s.handleDeviceHeartbeat))
	mux.HandleFunc("POST /api/v1/device/printers/sync", s.requireDevice(s.handleDevicePrintersSync))
	mux.HandleFunc("GET /api/v1/device/sync", s.requireDevice(s.handleDeviceSync))
	mux.HandleFunc("GET /api/v1/device/jobs/{job_id}", s.requireDevice(s.handleDeviceGetJob))
	mux.HandleFunc("GET /api/v1/device/jobs/{job_id}/content", s.requireDevice(s.handleDeviceContent))
	mux.HandleFunc("POST /api/v1/device/jobs/{job_id}/received", s.requireDevice(s.handleDeviceReceived))
	mux.HandleFunc("POST /api/v1/device/jobs/{job_id}/claim", s.requireDevice(s.handleDeviceClaim))
	mux.HandleFunc("PUT /api/v1/device/jobs/{job_id}/settings", s.requireDevice(s.handleDeviceUpdateSettings))
	mux.HandleFunc("POST /api/v1/device/jobs/{job_id}/attempts", s.requireDevice(s.handleDeviceCreateAttempt))
	mux.HandleFunc("PATCH /api/v1/device/jobs/{job_id}/attempts/{attempt_id}", s.requireDevice(s.handleDevicePatchAttempt))
	mux.HandleFunc("DELETE /api/v1/device/jobs/{job_id}", s.requireDevice(s.handleDeviceDelete))
	mux.HandleFunc("POST /api/v1/device/events/batch", s.requireDevice(s.handleDeviceEventsBatch))
}

func (s *Server) spaHandler(dir string) http.Handler {
	fs := http.FileServer(http.Dir(dir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == "" {
			p = "/"
		}
		clean := filepath.Clean("/" + p)
		full := filepath.Join(dir, filepath.FromSlash(clean))
		if info, err := os.Stat(full); err == nil && !info.IsDir() {
			if strings.HasPrefix(clean, "/assets/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			}
			fs.ServeHTTP(w, r)
			return
		}
		// SPA fallback for navigation routes without an extension.
		if filepath.Ext(clean) == "" {
			index := filepath.Join(dir, "index.html")
			if _, err := os.Stat(index); err == nil {
				w.Header().Set("Cache-Control", "no-cache")
				http.ServeFile(w, r, index)
				return
			}
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		http.NotFound(w, r)
	})
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if err := s.pool.Ping(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "unavailable", "checks": map[string]any{"database": "down"}})
		return
	}
	checks := map[string]any{"database": "ok", "storage": "ok"}
	status := http.StatusOK
	if s.store == nil {
		checks["storage"] = "not_configured"
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, map[string]any{"status": map[bool]string{true: "ok", false: "degraded"}[status == http.StatusOK], "checks": checks})
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if strings.HasPrefix(h, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	}
	return ""
}

func (s *Server) requireUser(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := bearerToken(r)
		if tok == "" {
			writeError(w, r, apperr.New(apperr.CodeUnauthorized, "требуется авторизация", nil))
			return
		}
		userID, err := s.tokens.Parse(tok, time.Now())
		if err != nil {
			writeError(w, r, apperr.New(apperr.CodeUnauthorized, "сессия истекла или недействительна", nil))
			return
		}
		user, err := s.users.GetUser(r.Context(), userID)
		if err != nil {
			writeError(w, r, err)
			return
		}
		switch user.Status {
		case contracts.UserBlocked:
			writeError(w, r, apperr.New(apperr.CodeUserBlocked, "Доступ заблокирован администратором", nil))
			return
		case contracts.UserPending:
			writeError(w, r, apperr.New(apperr.CodeUserPending, "Доступ ожидает одобрения администратора", nil))
			return
		case contracts.UserApproved:
		default:
			writeError(w, r, apperr.New(apperr.CodeForbidden, "Доступ запрещён", nil))
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), ctxKeyUserID, userID))
		next(w, r)
	}
}

func (s *Server) requireDevice(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pcID := strings.TrimSpace(r.Header.Get("X-PC-ID"))
		cred := strings.TrimSpace(r.Header.Get("X-PC-Credential"))
		if pcID == "" || cred == "" {
			if authz := bearerToken(r); authz != "" {
				parts := strings.SplitN(authz, ":", 2)
				if len(parts) == 2 {
					pcID, cred = parts[0], parts[1]
				}
			}
		}
		if pcID == "" || cred == "" {
			writeError(w, r, apperr.New(apperr.CodeUnauthorized, "требуется аутентификация устройства", nil))
			return
		}
		node, err := s.devices.Authenticate(r.Context(), pcID, cred)
		if err != nil {
			writeError(w, r, err)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), ctxKeyPCID, node.ID))
		next(w, r)
	}
}

func pcIDFrom(r *http.Request) string {
	v, _ := r.Context().Value(ctxKeyPCID).(string)
	return v
}

func userIDFrom(r *http.Request) int64 {
	v, _ := r.Context().Value(ctxKeyUserID).(int64)
	return v
}

func idempotencyKey(r *http.Request, bodyKey string) string {
	if strings.TrimSpace(bodyKey) != "" {
		return strings.TrimSpace(bodyKey)
	}
	return strings.TrimSpace(r.Header.Get("Idempotency-Key"))
}

var _ = errors.Is
