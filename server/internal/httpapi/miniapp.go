package httpapi

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"printsystem/contracts"
	"printsystem/server/internal/apperr"
	"printsystem/server/internal/auth"
	"printsystem/server/internal/jobs"
	"printsystem/server/internal/printers"
	"printsystem/server/internal/storage"
)

func (s *Server) handleMiniAppAuth(w http.ResponseWriter, r *http.Request) {
	var body struct {
		InitData string `json:"init_data"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	if strings.TrimSpace(s.cfg.BotToken) == "" {
		writeError(w, r, apperr.New(apperr.CodeUnauthorized, "Telegram-бот не настроен на сервере", nil))
		return
	}
	now := time.Now().UTC()
	maxAge := time.Duration(s.cfg.Server.InitDataMaxAgeSec) * time.Second
	iu, _, err := auth.VerifyInitData(body.InitData, s.cfg.BotToken, maxAge, now)
	if err != nil {
		s.log.Warn("miniapp auth rejected", "reason", err.Error())
		writeError(w, r, apperr.New(apperr.CodeUnauthorized, "Не удалось проверить данные Telegram. Откройте Mini App из бота.", nil))
		return
	}
	user, created, err := s.users.SyncTelegramUser(r.Context(), auth.TelegramProfile{
		ID: iu.ID, Username: iu.Username, FirstName: iu.FirstName, LastName: iu.LastName,
	}, now)
	if err != nil {
		writeError(w, r, err)
		return
	}
	switch user.Status {
	case contracts.UserBlocked:
		writeError(w, r, apperr.New(apperr.CodeUserBlocked, "Доступ заблокирован администратором", nil))
		return
	case contracts.UserPending:
		if created {
			s.notifyAdminsNewUser(r, user)
		}
		writeError(w, r, apperr.New(apperr.CodeUserPending, "Доступ ожидает одобрения администратора", nil))
		return
	case contracts.UserApproved:
	default:
		writeError(w, r, apperr.New(apperr.CodeForbidden, "Доступ запрещён", nil))
		return
	}
	token, expiresIn, err := s.tokens.Issue(user.TelegramID, now)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": token,
		"expires_in":   expiresIn,
		"user": map[string]any{
			"telegram_id": user.TelegramID,
			"status":      user.Status,
			"username":    user.Username,
			"first_name":  user.FirstName,
			"last_name":   user.LastName,
		},
	})
}

func (s *Server) handleMiniAppPrinters(w http.ResponseWriter, r *http.Request) {
	items, err := s.printers.ListPublished(r.Context(), s.jobs.Now())
	if err != nil {
		writeError(w, r, err)
		return
	}
	if items == nil {
		items = []printers.PublishedPrinter{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleMiniAppListJobs(w http.ResponseWriter, r *http.Request) {
	list, err := s.jobs.ListForUser(r.Context(), userIDFrom(r), 50)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": list})
}

func (s *Server) handleMiniAppGetJob(w http.ResponseWriter, r *http.Request) {
	view, err := s.jobs.ViewForUser(r.Context(), userIDFrom(r), r.PathValue("job_id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleMiniAppPreview(w http.ResponseWriter, r *http.Request) {
	j, err := s.jobs.GetForUser(r.Context(), userIDFrom(r), r.PathValue("job_id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	now := s.jobs.Now()
	if !now.Before(j.ExpiresAt) {
		writeError(w, r, apperr.New(apperr.CodeJobExpired, "Срок хранения задания истёк", nil))
		return
	}
	if j.PDFStorageKey == nil || j.Status == contracts.JobCompleted || j.Status == contracts.JobCancelled || j.Status == contracts.JobExpired || j.Status == contracts.JobDeletedOnPC {
		writeError(w, r, apperr.New(apperr.CodeNotFound, "PDF задания уже удалён", nil))
		return
	}
	f, err := s.store.Open(*j.PDFStorageKey)
	if errors.Is(err, storage.ErrNotFound) {
		writeError(w, r, apperr.New(apperr.CodeNotFound, "PDF задания отсутствует", nil))
		return
	}
	if err != nil {
		writeError(w, r, err)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		writeError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	w.Header().Set("Content-Disposition", `inline; filename="preview.pdf"`)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-PDF-SHA256", j.PDFSHA256)
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, f)
}

func (s *Server) handleMiniAppUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ExpectedRevision int64                   `json:"expected_revision"`
		PrinterID        string                  `json:"printer_id"`
		CapabilitiesHash string                  `json:"capabilities_hash"`
		Settings         contracts.PrintSettings `json:"settings"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	if strings.TrimSpace(body.PrinterID) == "" {
		writeError(w, r, apperr.New(apperr.CodeValidation, "printer_id обязателен", nil))
		return
	}
	view, err := s.jobs.UpdateSettingsForUser(r.Context(), userIDFrom(r), r.PathValue("job_id"), jobs.SettingsInput{
		ExpectedRevision: body.ExpectedRevision, PrinterID: body.PrinterID,
		CapabilitiesHash: body.CapabilitiesHash, Settings: body.Settings,
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleMiniAppConfirm(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ExpectedRevision int64  `json:"expected_revision"`
		IdempotencyKey   string `json:"idempotency_key"`
	}
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &body); err != nil {
			writeError(w, r, err)
			return
		}
	}
	key := idempotencyKey(r, body.IdempotencyKey)
	uid := userIDFrom(r)
	jobID := r.PathValue("job_id")
	if _, err := s.jobs.Confirm(r.Context(), uid, jobID, jobs.ConfirmInput{ExpectedRevision: body.ExpectedRevision, IdempotencyKey: key}); err != nil {
		writeError(w, r, err)
		return
	}
	view, err := s.jobs.ViewForUser(r.Context(), uid, jobID)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleMiniAppDeleteJob(w http.ResponseWriter, r *http.Request) {
	if err := s.jobs.DeleteForUser(r.Context(), userIDFrom(r), r.PathValue("job_id")); err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

// notifyAdminsNewUser enqueues approval prompts to all configured admins.
func (s *Server) notifyAdminsNewUser(r *http.Request, u contracts.User) {
	if s.outbox == nil || len(s.cfg.Telegram.AdminIDs) == 0 {
		return
	}
	now := s.jobs.Now()
	name := strings.TrimSpace(u.FirstName + " " + u.LastName)
	if name == "" {
		name = "без имени"
	}
	text := fmt.Sprintf("Новый пользователь запрашивает доступ:\nID: %d\nИмя: %s", u.TelegramID, name)
	if u.Username != "" {
		text += "\nUsername: @" + u.Username
	}
	markup := map[string]any{
		"inline_keyboard": [][]map[string]any{
			{
				{"text": "Одобрить", "callback_data": fmt.Sprintf("adm:approve:%d", u.TelegramID)},
				{"text": "Заблокировать", "callback_data": fmt.Sprintf("adm:block:%d", u.TelegramID)},
			},
		},
	}
	for _, adminID := range s.cfg.Telegram.AdminIDs {
		params := map[string]any{"chat_id": adminID, "text": text, "reply_markup": markup, "disable_web_page_preview": true}
		if err := s.outbox.Enqueue(r.Context(), nil, fmt.Sprintf("admin:newuser:%d:%d", u.TelegramID, adminID), adminID, "sendMessage", params, now); err != nil {
			s.log.Warn("enqueue admin new-user notification failed", "error", err)
		}
	}
}
