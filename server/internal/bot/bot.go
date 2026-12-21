// Package bot implements Telegram long polling, user onboarding, document
// intake, admin commands and album collection.
package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"printsystem/contracts"
	"printsystem/server/internal/apperr"
	"printsystem/server/internal/auth"
	"printsystem/server/internal/convertclient"
	"printsystem/server/internal/devices"
	"printsystem/server/internal/jobs"
	"printsystem/server/internal/telegram"
)

type Bot struct {
	cfg      Config
	client   *telegram.Client
	auth     *auth.Service
	devices  *devices.Service
	jobs     *jobs.Service
	convert  *convertclient.Client
	pool     *pgxpool.Pool
	log      *slog.Logger
	now      func() time.Time
	renameMu sync.Mutex
	renames  map[int64]string
}

type Config struct {
	AdminIDs        []int64
	PublicBaseURL   string
	MiniAppPath     string
	MaxSourceBytes  int64
	MediaGroupQuiet time.Duration
	PollingTimeout  time.Duration
}

type Deps struct {
	Config  Config
	Client  *telegram.Client
	Auth    *auth.Service
	Devices *devices.Service
	Jobs    *jobs.Service
	Convert *convertclient.Client
	Pool    *pgxpool.Pool
	Log     *slog.Logger
}

func New(d Deps) *Bot {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	if d.Config.MaxSourceBytes <= 0 {
		d.Config.MaxSourceBytes = contracts.MaxSourceFileBytes
	}
	if d.Config.MediaGroupQuiet <= 0 {
		d.Config.MediaGroupQuiet = 2 * time.Second
	}
	if d.Config.PollingTimeout <= 0 {
		d.Config.PollingTimeout = 50 * time.Second
	}
	return &Bot{
		cfg: d.Config, client: d.Client, auth: d.Auth, devices: d.Devices, jobs: d.Jobs,
		convert: d.Convert, pool: d.Pool, log: d.Log, now: time.Now, renames: map[int64]string{},
	}
}

func (b *Bot) isAdmin(id int64) bool {
	for _, a := range b.cfg.AdminIDs {
		if a == id {
			return true
		}
	}
	return false
}

func (b *Bot) miniAppURL(jobID string) string {
	u := strings.TrimRight(b.cfg.PublicBaseURL, "/") + b.cfg.MiniAppPath
	if jobID != "" {
		u += "?job=" + jobID
	}
	return u
}

// Run polls Telegram updates until ctx is cancelled.
func (b *Bot) Run(ctx context.Context) {
	if b.client == nil || b.client.Token == "" {
		b.log.Warn("telegram bot disabled: TELEGRAM_BOT_TOKEN is empty")
		return
	}
	// Clean up stale locks/state from previous crashes.
	_, _ = b.pool.Exec(ctx, `UPDATE telegram_media_groups SET finalized_at=now() WHERE finalized_at IS NULL AND last_update_at < now() - interval '1 hour'`)
	var offset int64
	_ = b.pool.QueryRow(ctx, `SELECT COALESCE(MAX(update_id),0)+1 FROM processed_telegram_updates`).Scan(&offset)
	var mediaWG sync.WaitGroup
	mediaWG.Add(1)
	go func() {
		defer mediaWG.Done()
		b.mediaGroupLoop(ctx)
	}()
	defer mediaWG.Wait()

	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		timeoutSec := int(b.cfg.PollingTimeout.Seconds())
		if timeoutSec < 1 {
			timeoutSec = 1
		}
		pollCtx, cancel := context.WithTimeout(ctx, b.cfg.PollingTimeout+15*time.Second)
		updates, err := b.client.GetUpdates(pollCtx, offset, timeoutSec)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			delay := backoff
			if ae, ok := err.(*telegram.APIError); ok && ae.RetryAfter > 0 {
				delay = time.Duration(ae.RetryAfter) * time.Second
			}
			b.log.Warn("telegram getUpdates failed", "error", err.Error(), "retry_in", delay.String())
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			if backoff < 30*time.Second {
				backoff *= 2
			}
			continue
		}
		backoff = time.Second
		for _, upd := range updates {
			if upd.UpdateID >= offset {
				offset = upd.UpdateID + 1
			}
			if err := b.handleUpdate(ctx, upd); err != nil {
				b.log.Error("telegram update handling failed", "update_id", upd.UpdateID, "error", err.Error())
			}
			// Mark update processed regardless to avoid poison-message loops.
			_, _ = b.pool.Exec(ctx, `INSERT INTO processed_telegram_updates(update_id, processed_at) VALUES ($1,$2)
				ON CONFLICT (update_id) DO NOTHING`, upd.UpdateID, b.now().UTC())
		}
	}
}

func (b *Bot) handleUpdate(ctx context.Context, upd telegram.Update) error {
	switch {
	case upd.CallbackQuery != nil:
		return b.handleCallback(ctx, upd.CallbackQuery)
	case upd.Message != nil:
		return b.handleMessage(ctx, upd.Message)
	}
	return nil
}

func (b *Bot) sendMessage(ctx context.Context, chatID int64, text string, markup any) int64 {
	if len(text) > 4000 {
		text = text[:4000] + "…"
	}
	id, err := b.client.SendMessage(ctx, chatID, text, markup)
	if err != nil {
		b.log.Warn("telegram sendMessage failed", "chat_id", chatID, "error", err.Error())
	}
	return id
}

func (b *Bot) syncUser(ctx context.Context, from *telegram.User) (contracts.User, bool, error) {
	return b.auth.SyncTelegramUser(ctx, auth.TelegramProfile{
		ID: from.ID, Username: from.Username, FirstName: from.FirstName, LastName: from.LastName,
	}, b.now().UTC())
}

func (b *Bot) handleMessage(ctx context.Context, msg *telegram.Message) error {
	if msg.Chat.Type != "private" || msg.From == nil || msg.From.IsBot {
		return nil // bot works only in private chats
	}
	user, created, err := b.syncUser(ctx, msg.From)
	if err != nil {
		return err
	}
	switch user.Status {
	case contracts.UserBlocked:
		b.sendMessage(ctx, msg.Chat.ID, "Ваш доступ заблокирован администратором.", nil)
		return nil
	case contracts.UserPending:
		if created {
			b.notifyAdminsPending(ctx, user)
		}
		b.sendMessage(ctx, msg.Chat.ID, "Заявка на доступ отправлена администратору. Ожидайте одобрения.", nil)
		return nil
	}
	// Admin rename state consumes next text message.
	text := strings.TrimSpace(msg.Text)
	if text != "" && strings.HasPrefix(text, "/") {
		return b.handleCommand(ctx, msg, user, text)
	}
	if b.consumeRename(ctx, msg, text) {
		return nil
	}
	// Content intake.
	if msg.MediaGroupID != "" {
		return b.collectMediaGroupItem(ctx, msg, user)
	}
	switch {
	case msg.Document != nil:
		if msg.Document.FileSize > b.cfg.MaxSourceBytes {
			b.sendMessage(ctx, msg.Chat.ID, "Файл превышает лимит 20 МБ. Сожмите документ или разделите его на части.", nil)
			return nil
		}
		data, err := b.downloadFile(ctx, msg.Document.FileID, msg.Document.FileSize)
		if err != nil {
			b.replyFileError(ctx, msg.Chat.ID, err)
			return nil
		}
		name := msg.Document.FileName
		if name == "" {
			name = "document"
		}
		return b.processSource(ctx, user, msg.Chat.ID, contracts.KindUnknown, [][]byte{data}, []string{name}, "", name)
	case len(msg.Photo) > 0:
		largest := msg.Photo[len(msg.Photo)-1]
		if largest.FileSize > b.cfg.MaxSourceBytes {
			b.sendMessage(ctx, msg.Chat.ID, "Фото превышает лимит 20 МБ.", nil)
			return nil
		}
		data, err := b.downloadFile(ctx, largest.FileID, largest.FileSize)
		if err != nil {
			b.replyFileError(ctx, msg.Chat.ID, err)
			return nil
		}
		return b.processSource(ctx, user, msg.Chat.ID, contracts.KindUnknown, [][]byte{data}, []string{"photo.jpg"}, "", "photo.jpg")
	case text != "":
		return b.processSource(ctx, user, msg.Chat.ID, contracts.KindText, nil, nil, text, "text.txt")
	default:
		b.sendMessage(ctx, msg.Chat.ID, "Отправьте документ (PDF, DOC, DOCX, ODT, изображение) или текст сообщением.", nil)
		return nil
	}
}

func (b *Bot) downloadFile(ctx context.Context, fileID string, expectedSize int64) ([]byte, error) {
	if expectedSize > b.cfg.MaxSourceBytes {
		return nil, telegram.ErrFileTooLarge
	}
	f, err := b.client.GetFile(ctx, fileID)
	if err != nil {
		return nil, err
	}
	if f.FileSize > b.cfg.MaxSourceBytes {
		return nil, telegram.ErrFileTooLarge
	}
	return b.client.DownloadFile(ctx, f.FilePath, b.cfg.MaxSourceBytes)
}

func (b *Bot) replyFileError(ctx context.Context, chatID int64, err error) {
	if errors.Is(err, telegram.ErrFileTooLarge) {
		b.sendMessage(ctx, chatID, "Файл превышает лимит 20 МБ.", nil)
		return
	}
	b.log.Warn("telegram file download failed", "error", err.Error())
	b.sendMessage(ctx, chatID, "Не удалось скачать файл из Telegram. Попробуйте отправить его ещё раз.", nil)
}

func (b *Bot) notifyAdminsPending(ctx context.Context, u contracts.User) {
	name := strings.TrimSpace(u.FirstName + " " + u.LastName)
	if name == "" {
		name = "без имени"
	}
	text := fmt.Sprintf("Новый пользователь запрашивает доступ:\nID: %d\nИмя: %s", u.TelegramID, name)
	if u.Username != "" {
		text += "\nUsername: @" + u.Username
	}
	markup := map[string]any{
		"inline_keyboard": [][]map[string]any{{
			{"text": "Одобрить", "callback_data": fmt.Sprintf("adm:approve:%d", u.TelegramID)},
			{"text": "Заблокировать", "callback_data": fmt.Sprintf("adm:block:%d", u.TelegramID)},
		}},
	}
	for _, adminID := range b.cfg.AdminIDs {
		b.sendMessage(ctx, adminID, text, markup)
	}
}

// processSource converts source content to PDF and creates a job, then sends
// the Mini App button.
func (b *Bot) processSource(ctx context.Context, user contracts.User, chatID int64, kind contracts.SourceKind, files [][]byte, names []string, text string, displayName string) error {
	// Show typing/processing hint only for slow conversions.
	var firstData []byte
	if len(files) > 0 {
		firstData = files[0]
	} else {
		firstData = []byte(text)
	}
	if int64(len(firstData)) > b.cfg.MaxSourceBytes {
		b.sendMessage(ctx, chatID, "Файл превышает лимит 20 МБ.", nil)
		return nil
	}
	if kind == contracts.KindUnknown {
		detected, err := contracts.DetectSourceKind(firstData)
		if err != nil {
			b.sendMessage(ctx, chatID, "Формат файла не поддерживается или файл повреждён. Поддерживаются PDF, DOC, DOCX, ODT, JPEG, PNG, WebP, TIFF и обычный текст.", nil)
			return nil
		}
		kind = detected
	}
	// Multi-file album: validate each file is an image.
	if len(files) > 1 {
		for i, f := range files {
			k, err := contracts.DetectSourceKind(f)
			if err != nil || !k.IsImage() {
				b.sendMessage(ctx, chatID, fmt.Sprintf("Изображение №%d в альбоме повреждено или не поддерживается.", i+1), nil)
				return nil
			}
		}
		kind = contracts.KindJPEG
		// Converter picks actual format per file by content; group kind decides images path.
	}
	convCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	res, err := b.convert.Normalize(convCtx, kind, files, names, text)
	if err != nil {
		ae, ok := apperr.As(err)
		msg := "Не удалось обработать документ."
		if ok {
			switch ae.Code {
			case apperr.CodePDFPassword:
				msg = "PDF защищён паролем. Загрузите версию без пароля."
			case apperr.CodeUnsupportedFile:
				msg = "Формат файла не поддерживается или файл повреждён."
			case apperr.CodeFileTooLarge:
				msg = "Файл превышает лимит 20 МБ."
			case apperr.CodeConversionFailed:
				msg = "Не удалось преобразовать документ в PDF. Проверьте файл и попробуйте снова."
			}
		}
		b.log.Warn("conversion failed", "telegram_id", user.TelegramID, "error", err.Error())
		b.sendMessage(ctx, chatID, msg, nil)
		return nil
	}
	job, err := b.jobs.Create(ctx, jobs.CreateInput{
		UserID: user.TelegramID, ChatID: chatID, SourceFilename: displayName,
		SourceMIME: kind.MIME(), SourceData: firstData, PDF: res.PDF, PageCount: res.PageCount,
		SourceSHA256: sha256Hex(firstData), PDFSHA256: res.SHA256,
	})
	if err != nil {
		b.log.Error("create job failed", "telegram_id", user.TelegramID, "error", err.Error())
		b.sendMessage(ctx, chatID, "Не удалось сохранить задание. Попробуйте позже.", nil)
		return nil
	}
	textOut := fmt.Sprintf("Документ «%s» принят: %d стр.\nНажмите «Настроить печать», выберите принтер и параметры в Mini App.", job.SourceFilename, job.PageCount)
	markup := map[string]any{
		"inline_keyboard": [][]map[string]any{{
			{"text": "Настроить печать", "web_app": map[string]any{"url": b.miniAppURL(job.ID)}},
		}},
	}
	if msgID := b.sendMessage(ctx, chatID, textOut, markup); msgID > 0 {
		_, _ = b.pool.Exec(ctx, `UPDATE print_jobs SET telegram_message_id=$2 WHERE id=$1`, job.ID, msgID)
	}
	return nil
}

func sha256Hex(data []byte) string {
	// local helper to avoid importing crypto/sha256 in multiple spellings
	return sha256Sum(data)
}

// --- Media groups (albums) ---

type albumItem struct {
	FileID       string `json:"file_id"`
	FileUniqueID string `json:"file_unique_id"`
	FileName     string `json:"file_name,omitempty"`
	MimeType     string `json:"mime_type,omitempty"`
	FileSize     int64  `json:"file_size,omitempty"`
	MessageID    int64  `json:"message_id"`
	IsPhoto      bool   `json:"is_photo"`
}

func (b *Bot) collectMediaGroupItem(ctx context.Context, msg *telegram.Message, user contracts.User) error {
	var item *albumItem
	if msg.Document != nil {
		item = &albumItem{FileID: msg.Document.FileID, FileUniqueID: msg.Document.FileUniqueID, FileName: msg.Document.FileName, MimeType: msg.Document.MimeType, FileSize: msg.Document.FileSize, MessageID: msg.MessageID}
	} else if len(msg.Photo) > 0 {
		p := msg.Photo[len(msg.Photo)-1]
		item = &albumItem{FileID: p.FileID, FileUniqueID: p.FileUniqueID, FileSize: p.FileSize, MessageID: msg.MessageID, IsPhoto: true, FileName: "photo.jpg"}
	} else {
		return nil
	}
	if item.FileSize > b.cfg.MaxSourceBytes {
		b.sendMessage(ctx, msg.Chat.ID, "Одно из вложений альбома превышает лимит 20 МБ. Альбом не будет обработан.", nil)
		// still store item so album completes with error
	}
	now := b.now().UTC()
	tx, err := b.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var itemsRaw []byte
	var existingUser int64
	err = tx.QueryRow(ctx, `SELECT user_telegram_id, items FROM telegram_media_groups WHERE media_group_id=$1 FOR UPDATE`, msg.MediaGroupID).Scan(&existingUser, &itemsRaw)
	var items []albumItem
	if err == nil {
		if existingUser != user.TelegramID {
			return nil
		}
		_ = json.Unmarshal(itemsRaw, &items)
	} else if !errors.Is(err, pgxErrNoRows) {
		return err
	}
	for _, it := range items {
		if it.FileUniqueID == item.FileUniqueID {
			_, _ = tx.Exec(ctx, `UPDATE telegram_media_groups SET last_update_at=$2 WHERE media_group_id=$1`, msg.MediaGroupID, now)
			return tx.Commit(ctx)
		}
	}
	items = append(items, *item)
	raw, _ := json.Marshal(items)
	if existingUser == 0 {
		_, err = tx.Exec(ctx, `INSERT INTO telegram_media_groups(media_group_id, user_telegram_id, chat_id, items, last_update_at)
			VALUES ($1,$2,$3,$4::jsonb,$5)`, msg.MediaGroupID, user.TelegramID, msg.Chat.ID, string(raw), now)
	} else {
		_, err = tx.Exec(ctx, `UPDATE telegram_media_groups SET items=$2::jsonb, last_update_at=$3 WHERE media_group_id=$1`, msg.MediaGroupID, string(raw), now)
	}
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (b *Bot) mediaGroupLoop(ctx context.Context) {
	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.finalizeDueMediaGroups(ctx)
		}
	}
}

func (b *Bot) finalizeDueMediaGroups(ctx context.Context) {
	cutoff := b.now().UTC().Add(-b.cfg.MediaGroupQuiet)
	rows, err := b.pool.Query(ctx, `SELECT media_group_id FROM telegram_media_groups
		WHERE finalized_at IS NULL AND last_update_at <= $1 ORDER BY last_update_at LIMIT 20`, cutoff)
	if err != nil {
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		b.finalizeMediaGroup(ctx, id)
	}
}

func (b *Bot) finalizeMediaGroup(ctx context.Context, mediaGroupID string) {
	tx, err := b.pool.Begin(ctx)
	if err != nil {
		return
	}
	defer tx.Rollback(ctx)
	var userID, chatID int64
	var itemsRaw []byte
	err = tx.QueryRow(ctx, `UPDATE telegram_media_groups SET finalized_at=$2
		WHERE media_group_id=$1 AND finalized_at IS NULL
		RETURNING user_telegram_id, chat_id, items`, mediaGroupID, b.now().UTC()).Scan(&userID, &chatID, &itemsRaw)
	if err != nil {
		return
	}
	if err := tx.Commit(ctx); err != nil {
		return
	}
	var items []albumItem
	if err := json.Unmarshal(itemsRaw, &items); err != nil || len(items) == 0 {
		return
	}
	// Order by message_id (album order).
	for i := 0; i < len(items); i++ {
		for j := i + 1; j < len(items); j++ {
			if items[j].MessageID < items[i].MessageID {
				items[i], items[j] = items[j], items[i]
			}
		}
	}
	user, err := b.auth.GetUser(ctx, userID)
	if err != nil {
		return
	}
	if user.Status != contracts.UserApproved {
		return
	}
	// Albums containing non-images are rejected with a clear message.
	docs := 0
	for _, it := range items {
		if !it.IsPhoto {
			docs++
		}
	}
	if docs > 0 {
		b.sendMessage(ctx, chatID, "Альбом с документами не поддерживается. Отправьте документ отдельным сообщением (несколько изображений в одном альбоме печатаются как одно задание).", nil)
		return
	}
	var files [][]byte
	var names []string
	for i, it := range items {
		if it.FileSize > b.cfg.MaxSourceBytes {
			b.sendMessage(ctx, chatID, "Одно из изображений альбома превышает лимит 20 МБ. Альбом не будет обработан.", nil)
			return
		}
		data, err := b.downloadFile(ctx, it.FileID, it.FileSize)
		if err != nil {
			b.replyFileError(ctx, chatID, err)
			return
		}
		files = append(files, data)
		names = append(names, fmt.Sprintf("image-%02d.jpg", i+1))
	}
	_ = b.processSource(ctx, user, chatID, contracts.KindJPEG, files, names, "", fmt.Sprintf("Фото (%d стр.).pdf", len(files)))
	_ = uuid.NewString
}
