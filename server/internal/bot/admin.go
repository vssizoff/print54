package bot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"printsystem/contracts"
	"printsystem/server/internal/telegram"
)

var pgxErrNoRows = pgx.ErrNoRows

func sha256Sum(data []byte) string {
	s := sha256.Sum256(data)
	return hex.EncodeToString(s[:])
}

func (b *Bot) handleCommand(ctx context.Context, msg *telegram.Message, user contracts.User, text string) error {
	fields := strings.Fields(text)
	cmd := strings.ToLower(strings.SplitN(fields[0], "@", 2)[0])
	args := fields[1:]
	isAdmin := b.isAdmin(user.TelegramID)
	switch cmd {
	case "/start":
		intro := "Здравствуйте! Отправьте документ (PDF, DOC, DOCX, ODT, изображение) или текст сообщением — я подготовлю задание для печати. Затем выберите принтер и настройки в Mini App.\n\nЛимит файла: 20 МБ. Пароль-защищённые PDF не поддерживаются."
		if isAdmin {
			intro += "\n\nАдминистрирование: /admin"
		}
		b.sendMessage(ctx, msg.Chat.ID, intro, nil)
	case "/help":
		b.sendMessage(ctx, msg.Chat.ID, "Отправьте файл или текст. Настройка печати — в Mini App по кнопке под сообщением. Печать запускается только оператором на ПК.\nКоманды: /start, /help, /id", nil)
	case "/id":
		b.sendMessage(ctx, msg.Chat.ID, fmt.Sprintf("Ваш Telegram ID: %d\nСтатус: %s", user.TelegramID, user.Status), nil)
	case "/cancel":
		if b.clearRename(user.TelegramID) {
			b.sendMessage(ctx, msg.Chat.ID, "Действие отменено.", nil)
		}
	case "/admin":
		if !isAdmin {
			b.sendMessage(ctx, msg.Chat.ID, "Команда доступна только администраторам.", nil)
			return nil
		}
		b.sendAdminMenu(ctx, msg.Chat.ID)
	case "/pending":
		if !isAdmin {
			return b.denyAdmin(ctx, msg.Chat.ID)
		}
		b.showPendingUsers(ctx, msg.Chat.ID, 0, 0)
	case "/users":
		if !isAdmin {
			return b.denyAdmin(ctx, msg.Chat.ID)
		}
		b.showUsers(ctx, msg.Chat.ID, 0, strings.Join(args, " "))
	case "/pcs":
		if !isAdmin {
			return b.denyAdmin(ctx, msg.Chat.ID)
		}
		b.showPCs(ctx, msg.Chat.ID, 0, 0)
	case "/token":
		if !isAdmin {
			return b.denyAdmin(ctx, msg.Chat.ID)
		}
		b.issueToken(ctx, msg.Chat.ID, msg.From.ID)
	case "/jobs":
		if !isAdmin {
			return b.denyAdmin(ctx, msg.Chat.ID)
		}
		b.showJobs(ctx, msg.Chat.ID, 0, 0)
	case "/stats":
		if !isAdmin {
			return b.denyAdmin(ctx, msg.Chat.ID)
		}
		b.showStats(ctx, msg.Chat.ID, 0, 0)
	case "/auth":
		if !isAdmin {
			return b.denyAdmin(ctx, msg.Chat.ID)
		}
		if len(args) > 0 {
			on := strings.ToLower(args[0]) == "on" || args[0] == "1" || strings.ToLower(args[0]) == "вкл"
			if strings.ToLower(args[0]) == "off" || args[0] == "0" || strings.ToLower(args[0]) == "выкл" {
				on = false
			}
			approved, revoked, err := b.auth.SetAuthorizationEnabled(ctx, msg.From.ID, on, b.now().UTC())
			if err != nil {
				b.sendMessage(ctx, msg.Chat.ID, "Ошибка: "+err.Error(), nil)
				return nil
			}
			state := map[bool]string{true: "включена", false: "выключена"}[on]
			text := "Авторизация " + state + "."
			if !on && approved > 0 {
				text += fmt.Sprintf(" Автоматически одобрено ожидающих: %d.", approved)
			}
			if on && revoked > 0 {
				text += fmt.Sprintf(" Возвращено в ожидание одобрения: %d.", revoked)
			}
			b.sendMessage(ctx, msg.Chat.ID, text, nil)
			return nil
		}
		b.showAuthStatus(ctx, msg.Chat.ID, 0, 0)
	default:
		if isAdmin {
			b.sendMessage(ctx, msg.Chat.ID, "Неизвестная команда. /admin — меню администратора.", nil)
		} else {
			b.sendMessage(ctx, msg.Chat.ID, "Неизвестная команда. Отправьте документ или текст для печати.", nil)
		}
	}
	return nil
}

func (b *Bot) denyAdmin(ctx context.Context, chatID int64) error {
	b.sendMessage(ctx, chatID, "Команда доступна только администраторам.", nil)
	return nil
}

func (b *Bot) sendAdminMenu(ctx context.Context, chatID int64) {
	if !b.isAdmin(chatID) {
		return
	}
	text := "Меню администратора:"
	markup := map[string]any{
		"inline_keyboard": [][]map[string]any{
			{{"text": "Пользователи", "callback_data": "adm:users"}, {"text": "Ожидающие", "callback_data": "adm:pending"}},
			{{"text": "ПК печати", "callback_data": "adm:pcs"}, {"text": "Токен регистрации ПК", "callback_data": "adm:token"}},
			{{"text": "Задания", "callback_data": "adm:jobs"}, {"text": "Статистика", "callback_data": "adm:stats"}},
			{{"text": "Авторизация", "callback_data": "adm:auth:show"}},
		},
	}
	b.sendMessage(ctx, chatID, text, markup)
}

func (b *Bot) answerCallback(ctx context.Context, cb *telegram.CallbackQuery, text string) {
	if err := b.client.AnswerCallbackQuery(ctx, cb.ID, text); err != nil {
		b.log.Debug("answerCallbackQuery failed", "error", err.Error())
	}
}

func (b *Bot) respondCallback(ctx context.Context, cb *telegram.CallbackQuery, text string, markup any) {
	b.answerCallback(ctx, cb, "")
	if cb.Message != nil {
		if err := b.client.EditMessageText(ctx, cb.Message.Chat.ID, cb.Message.MessageID, text, markup); err != nil {
			b.log.Debug("edit callback message failed", "error", err.Error())
		}
		return
	}
	if cb.From != nil {
		b.sendMessage(ctx, cb.From.ID, text, markup)
	}
}

func (b *Bot) handleCallback(ctx context.Context, cb *telegram.CallbackQuery) error {
	if cb.From == nil {
		return nil
	}
	// Sync/skip blocked users; admin identity is config-based.
	_, _, _ = b.syncUser(ctx, cb.From)
	if !b.isAdmin(cb.From.ID) {
		b.answerCallback(ctx, cb, "Недостаточно прав")
		return nil
	}
	data := cb.Data
	chatID := cb.From.ID
	var msgID int64
	if cb.Message != nil {
		chatID = cb.Message.Chat.ID
		msgID = cb.Message.MessageID
	}
	switch {
	case data == "adm:menu":
		b.respondCallback(ctx, cb, "Меню администратора:", adminMenuMarkup())
	case data == "adm:users":
		b.showUsers(ctx, chatID, msgID, "")
		b.answerCallback(ctx, cb, "")
	case data == "adm:pending":
		b.showPendingUsers(ctx, chatID, msgID, 0)
		b.answerCallback(ctx, cb, "")
	case data == "adm:pcs":
		b.showPCs(ctx, chatID, msgID, 0)
		b.answerCallback(ctx, cb, "")
	case data == "adm:jobs":
		b.showJobs(ctx, chatID, msgID, 0)
		b.answerCallback(ctx, cb, "")
	case data == "adm:stats":
		b.showStats(ctx, chatID, msgID, 0)
		b.answerCallback(ctx, cb, "")
	case data == "adm:token":
		b.answerCallback(ctx, cb, "Токен создан")
		b.issueToken(ctx, chatID, cb.From.ID)
	case data == "adm:auth:show":
		b.showAuthStatus(ctx, chatID, msgID, 0)
		b.answerCallback(ctx, cb, "")
	case data == "adm:auth:toggle":
		b.toggleAuth(ctx, cb, chatID, msgID)
	case strings.HasPrefix(data, "adm:approve:"):
		b.handleUserStatusCallback(ctx, cb, chatID, msgID, strings.TrimPrefix(data, "adm:approve:"), contracts.UserApproved)
	case strings.HasPrefix(data, "adm:block:"):
		b.handleUserStatusCallback(ctx, cb, chatID, msgID, strings.TrimPrefix(data, "adm:block:"), contracts.UserBlocked)
	case strings.HasPrefix(data, "adm:unblock:"):
		b.handleUserStatusCallback(ctx, cb, chatID, msgID, strings.TrimPrefix(data, "adm:unblock:"), contracts.UserApproved)
	case strings.HasPrefix(data, "adm:pc:rename:"):
		pcID := strings.TrimPrefix(data, "adm:pc:rename:")
		node, err := b.devices.GetNode(ctx, pcID)
		if err != nil {
			b.answerCallback(ctx, cb, "ПК не найден")
			return nil
		}
		b.setRename(cb.From.ID, pcID)
		b.answerCallback(ctx, cb, "Введите новое имя")
		b.sendMessage(ctx, chatID, fmt.Sprintf("Введите новое имя для ПК «%s» (текущее: %s). /cancel — отмена.", node.DisplayName, node.ID[:8]), map[string]any{"force_reply": true})
	case strings.HasPrefix(data, "adm:pc:revoke:"):
		pcID := strings.TrimPrefix(data, "adm:pc:revoke:")
		if _, err := b.devices.RevokeNode(ctx, cb.From.ID, pcID, b.now().UTC()); err != nil {
			b.answerCallback(ctx, cb, "Ошибка: "+err.Error())
			return nil
		}
		b.answerCallback(ctx, cb, "Доступ ПК отозван")
		b.showPCs(ctx, chatID, msgID, 0)
	case strings.HasPrefix(data, "adm:deljob:"):
		jobID := strings.TrimPrefix(data, "adm:deljob:")
		var owner int64
		err := b.pool.QueryRow(ctx, `SELECT user_telegram_id FROM print_jobs WHERE id=$1`, jobID).Scan(&owner)
		if err != nil {
			b.answerCallback(ctx, cb, "Задание не найдено")
			return nil
		}
		if err := b.jobs.DeleteForUser(ctx, owner, jobID); err != nil {
			if ae, ok := apperrAs(err); ok {
				b.answerCallback(ctx, cb, ae)
				return nil
			}
			b.answerCallback(ctx, cb, "Не удалось удалить задание")
			return nil
		}
		b.answerCallback(ctx, cb, "Задание удалено")
		b.showJobs(ctx, chatID, msgID, 0)
	default:
		b.answerCallback(ctx, cb, "Неизвестное действие")
	}
	return nil
}

func adminMenuMarkup() map[string]any {
	return map[string]any{
		"inline_keyboard": [][]map[string]any{
			{{"text": "Пользователи", "callback_data": "adm:users"}, {"text": "Ожидающие", "callback_data": "adm:pending"}},
			{{"text": "ПК печати", "callback_data": "adm:pcs"}, {"text": "Токен регистрации ПК", "callback_data": "adm:token"}},
			{{"text": "Задания", "callback_data": "adm:jobs"}, {"text": "Статистика", "callback_data": "adm:stats"}},
			{{"text": "Авторизация", "callback_data": "adm:auth:show"}},
		},
	}
}

func apperrAs(err error) (string, bool) {
	type coder interface{ Error() string }
	msg := err.Error()
	if i := strings.Index(msg, ": "); i > 0 {
		code := msg[:i]
		switch code {
		case "CONTROL_ALREADY_TRANSFERRED", "JOB_TERMINAL", "JOB_EXPIRED", "NOT_FOUND", "VALIDATION_ERROR":
			// translate common codes to a friendly message
			switch code {
			case "JOB_TERMINAL", "CONTROL_ALREADY_TRANSFERRED":
				return "Задание уже получено ПК — удалить его можно только на ПК", true
			case "NOT_FOUND":
				return "Задание не найдено", true
			case "JOB_EXPIRED":
				return "Срок хранения задания истёк", true
			default:
				return msg, true
			}
		}
	}
	var _ coder = err
	return msg, false
}

func (b *Bot) handleUserStatusCallback(ctx context.Context, cb *telegram.CallbackQuery, chatID, msgID int64, targetRaw string, status contracts.UserStatus) {
	var targetID int64
	if _, err := fmt.Sscan(targetRaw, &targetID); err != nil || targetID <= 0 {
		b.answerCallback(ctx, cb, "Некорректный ID")
		return
	}
	now := b.now().UTC()
	u, err := b.auth.SetUserStatus(ctx, cb.From.ID, targetID, status, now)
	if err != nil {
		b.answerCallback(ctx, cb, "Ошибка обновления статуса")
		return
	}
	b.answerCallback(ctx, cb, "Статус обновлён: "+string(status))
	summary := fmt.Sprintf("Пользователь %d\nИмя: %s %s\nUsername: %s\nСтатус: %s", u.TelegramID, u.FirstName, u.LastName, u.Username, u.Status)
	keyboard := userActionMarkup(u)
	if msgID != 0 && cb.Message != nil {
		_ = b.client.EditMessageText(ctx, chatID, msgID, summary, keyboard)
	} else {
		b.sendMessage(ctx, chatID, summary, keyboard)
	}
	switch status {
	case contracts.UserApproved:
		b.sendMessage(ctx, targetID, "Доступ одобрен! Отправьте документ или текст для печати.", nil)
	case contracts.UserBlocked:
		b.sendMessage(ctx, targetID, "Ваш доступ заблокирован администратором.", nil)
	}
}

func userActionMarkup(u contracts.User) map[string]any {
	row := []map[string]any{}
	switch u.Status {
	case contracts.UserPending:
		row = append(row,
			map[string]any{"text": "Одобрить", "callback_data": fmt.Sprintf("adm:approve:%d", u.TelegramID)},
			map[string]any{"text": "Заблокировать", "callback_data": fmt.Sprintf("adm:block:%d", u.TelegramID)},
		)
	case contracts.UserApproved:
		row = append(row, map[string]any{"text": "Заблокировать", "callback_data": fmt.Sprintf("adm:block:%d", u.TelegramID)})
	case contracts.UserBlocked:
		row = append(row, map[string]any{"text": "Разблокировать", "callback_data": fmt.Sprintf("adm:unblock:%d", u.TelegramID)})
	}
	kb := [][]map[string]any{}
	if len(row) > 0 {
		kb = append(kb, row)
	}
	kb = append(kb, []map[string]any{{"text": "← Меню", "callback_data": "adm:menu"}})
	return map[string]any{"inline_keyboard": kb}
}

func (b *Bot) showUsers(ctx context.Context, chatID, editMsgID int64, query string) {
	users, err := b.auth.ListUsers(ctx, chatID, query, 15)
	if err != nil {
		b.sendMessage(ctx, chatID, "Не удалось получить список пользователей.", nil)
		return
	}
	if len(users) == 0 {
		b.sendOrEdit(ctx, chatID, editMsgID, "Пользователи не найдены. Поиск: /users <id|имя|username>", map[string]any{"inline_keyboard": [][]map[string]any{{{"text": "← Меню", "callback_data": "adm:menu"}}}})
		return
	}
	var sb strings.Builder
	sb.WriteString("Пользователи:\n")
	for _, u := range users {
		name := strings.TrimSpace(u.FirstName + " " + u.LastName)
		uname := ""
		if u.Username != "" {
			uname = " @" + u.Username
		}
		fmt.Fprintf(&sb, "• %d — %s%s — %s\n", u.TelegramID, name, uname, u.Status)
	}
	// Show action keyboard for first user and navigation to all via commands;
	// for simplicity, put one approve/block row per user (up to 8 users).
	kb := [][]map[string]any{}
	for i, u := range users {
		if i >= 8 {
			break
		}
		label := fmt.Sprintf("%d (%s)", u.TelegramID, u.Status)
		switch u.Status {
		case contracts.UserPending:
			kb = append(kb, []map[string]any{
				{"text": "✅ " + label, "callback_data": fmt.Sprintf("adm:approve:%d", u.TelegramID)},
				{"text": "⛔", "callback_data": fmt.Sprintf("adm:block:%d", u.TelegramID)},
			})
		case contracts.UserApproved:
			kb = append(kb, []map[string]any{
				{"text": "⛔ " + label, "callback_data": fmt.Sprintf("adm:block:%d", u.TelegramID)},
			})
		case contracts.UserBlocked:
			kb = append(kb, []map[string]any{
				{"text": "✅ " + label, "callback_data": fmt.Sprintf("adm:unblock:%d", u.TelegramID)},
			})
		}
	}
	kb = append(kb, []map[string]any{{"text": "← Меню", "callback_data": "adm:menu"}})
	b.sendOrEdit(ctx, chatID, editMsgID, sb.String(), map[string]any{"inline_keyboard": kb})
}

func (b *Bot) showPendingUsers(ctx context.Context, chatID, editMsgID int64, _ int64) {
	users, err := b.auth.ListPendingUsers(ctx)
	if err != nil {
		b.sendMessage(ctx, chatID, "Не удалось получить список ожидающих.", nil)
		return
	}
	kb := [][]map[string]any{}
	var sb strings.Builder
	if len(users) == 0 {
		sb.WriteString("Ожидающих одобрения нет.")
	} else {
		sb.WriteString("Ожидают одобрения:\n")
		for i, u := range users {
			name := strings.TrimSpace(u.FirstName + " " + u.LastName)
			fmt.Fprintf(&sb, "• %d — %s @%s\n", u.TelegramID, name, u.Username)
			if i < 10 {
				kb = append(kb, []map[string]any{
					{"text": "✅ " + name + " (" + fmt.Sprint(u.TelegramID) + ")", "callback_data": fmt.Sprintf("adm:approve:%d", u.TelegramID)},
					{"text": "⛔", "callback_data": fmt.Sprintf("adm:block:%d", u.TelegramID)},
				})
			}
		}
	}
	kb = append(kb, []map[string]any{{"text": "← Меню", "callback_data": "adm:menu"}})
	b.sendOrEdit(ctx, chatID, editMsgID, sb.String(), map[string]any{"inline_keyboard": kb})
}

func (b *Bot) sendOrEdit(ctx context.Context, chatID, editMsgID int64, text string, markup any) {
	if editMsgID != 0 {
		err := b.client.EditMessageText(ctx, chatID, editMsgID, text, markup)
		if err == nil {
			return
		}
	}
	b.sendMessage(ctx, chatID, text, markup)
}

func (b *Bot) showPCs(ctx context.Context, chatID, editMsgID int64, _ int64) {
	nodes, err := b.devices.ListNodes(ctx, chatID)
	if err != nil {
		b.sendMessage(ctx, chatID, "Не удалось получить список ПК.", nil)
		return
	}
	var sb strings.Builder
	kb := [][]map[string]any{}
	if len(nodes) == 0 {
		sb.WriteString("ПК печати ещё не зарегистрированы. Создайте токен регистрации командой /token.")
	} else {
		sb.WriteString("ПК печати:\n")
		for _, n := range nodes {
			fmt.Fprintf(&sb, "• %s — %s — %s — %s\n", n.DisplayName, n.ID, strings.ToUpper(n.Platform), n.Status)
			short := n.ID
			if len(short) > 8 {
				short = short[:8]
			}
			row := []map[string]any{
				{"text": "✏️ " + n.DisplayName + " (" + short + ")", "callback_data": "adm:pc:rename:" + n.ID},
			}
			if n.RevokedAt == nil {
				row = append(row, map[string]any{"text": "⛔ Отозвать", "callback_data": "adm:pc:revoke:" + n.ID})
			}
			kb = append(kb, row)
		}
	}
	kb = append(kb, []map[string]any{{"text": "Токен регистрации", "callback_data": "adm:token"}, {"text": "← Меню", "callback_data": "adm:menu"}})
	b.sendOrEdit(ctx, chatID, editMsgID, sb.String(), map[string]any{"inline_keyboard": kb})
}

func (b *Bot) issueToken(ctx context.Context, chatID, adminID int64) {
	token, expiresAt, err := b.devices.CreateEnrollmentToken(ctx, adminID, b.now().UTC())
	if err != nil {
		b.sendMessage(ctx, chatID, "Не удалось создать токен регистрации (нужны права администратора).", nil)
		return
	}
	text := fmt.Sprintf("Одноразовый токен регистрации ПК (действует до %s):\n\n%s\n\nВведите его в приложении Print Service на ПК. Токен показывается один раз.",
		expiresAt.UTC().Format("02.01.2006 15:04 UTC"), token)
	b.sendMessage(ctx, chatID, text, nil)
}

func (b *Bot) showJobs(ctx context.Context, chatID, editMsgID int64, _ int64) {
	list, err := b.jobs.ListAll(ctx, 15)
	if err != nil {
		b.sendMessage(ctx, chatID, "Не удалось получить список заданий.", nil)
		return
	}
	var sb strings.Builder
	kb := [][]map[string]any{}
	if len(list) == 0 {
		sb.WriteString("Заданий пока нет.")
	} else {
		sb.WriteString("Последние задания:\n")
		for _, j := range list {
			short := j.ID
			if len(short) > 8 {
				short = short[:8]
			}
			fmt.Fprintf(&sb, "• %s | user %d | %s | %d стр. | %s\n", short, j.UserTelegramID, j.SourceFilename, j.PageCount, j.Status)
			if j.Status == contracts.JobAwaitingConfiguration || j.Status == contracts.JobQueued {
				kb = append(kb, []map[string]any{{"text": "🗑 Удалить " + short + " (" + j.SourceFilename + ")", "callback_data": "adm:deljob:" + j.ID}})
			}
		}
	}
	kb = append(kb, []map[string]any{{"text": "← Меню", "callback_data": "adm:menu"}})
	b.sendOrEdit(ctx, chatID, editMsgID, sb.String(), map[string]any{"inline_keyboard": kb})
}

func (b *Bot) showStats(ctx context.Context, chatID, editMsgID int64, _ int64) {
	var jobsTotal, completed, failed, pages, sheets int64
	_ = b.pool.QueryRow(ctx, `SELECT count(*),
		count(*) FILTER (WHERE status='completed'),
		count(*) FILTER (WHERE status='failed'),
		COALESCE(SUM(page_count),0),
		COALESCE(SUM(page_count * GREATEST(1, COALESCE((settings->>'copies')::int, 1))),0)
		FROM print_jobs`).Scan(&jobsTotal, &completed, &failed, &pages, &sheets)
	var usersTotal, pending, approved, blocked int64
	_ = b.pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE status='pending'),
		count(*) FILTER (WHERE status='approved'), count(*) FILTER (WHERE status='blocked') FROM users`).Scan(&usersTotal, &pending, &approved, &blocked)
	var nodesTotal, nodesOnline int64
	_ = b.pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE revoked_at IS NULL AND status='online' AND lease_until > now())
		FROM print_nodes`).Scan(&nodesTotal, &nodesOnline)
	var outboxFailed int64
	_ = b.pool.QueryRow(ctx, `SELECT count(*) FROM telegram_outbox WHERE status='failed'`).Scan(&outboxFailed)
	text := fmt.Sprintf("Статистика:\n\nЗадания: всего %d, завершено %d, ошибок %d\nСтраниц: %d, листов с учётом копий: %d\n\nПользователи: всего %d, одобрено %d, ожидают %d, заблокировано %d\n\nПК: всего %d, онлайн %d\nTelegram outbox failed: %d",
		jobsTotal, completed, failed, pages, sheets, usersTotal, approved, pending, blocked, nodesTotal, nodesOnline, outboxFailed)
	kb := map[string]any{"inline_keyboard": [][]map[string]any{{{"text": "← Меню", "callback_data": "adm:menu"}}}}
	b.sendOrEdit(ctx, chatID, editMsgID, text, kb)
}

func (b *Bot) showAuthStatus(ctx context.Context, chatID, editMsgID int64, _ int64) {
	enabled, err := b.auth.IsAuthorizationEnabled(ctx, nil)
	if err != nil {
		b.sendMessage(ctx, chatID, "Не удалось прочитать настройку авторизации.", nil)
		return
	}
	state := map[bool]string{true: "включена (новые пользователи ожидают одобрения)", false: "выключена (новые пользователи одобряются автоматически)"}[enabled]
	label := "Выключить авторизацию"
	if !enabled {
		label = "Включить авторизацию"
	}
	kb := map[string]any{"inline_keyboard": [][]map[string]any{
		{{"text": label, "callback_data": "adm:auth:toggle"}},
		{{"text": "← Меню", "callback_data": "adm:menu"}},
	}}
	b.sendOrEdit(ctx, chatID, editMsgID, "Авторизация сейчас "+state+".", kb)
}

func (b *Bot) toggleAuth(ctx context.Context, cb *telegram.CallbackQuery, chatID, msgID int64) {
	enabled, err := b.auth.IsAuthorizationEnabled(ctx, nil)
	if err != nil {
		b.answerCallback(ctx, cb, "Ошибка")
		return
	}
	nowEnabled := !enabled
	approved, revoked, err := b.auth.SetAuthorizationEnabled(ctx, cb.From.ID, nowEnabled, b.now().UTC())
	if err != nil {
		b.answerCallback(ctx, cb, "Ошибка: "+err.Error())
		return
	}
	b.answerCallback(ctx, cb, "Авторизация изменена")
	b.showAuthStatus(ctx, chatID, msgID, 0)
	if !nowEnabled && approved > 0 {
		b.sendMessage(ctx, chatID, fmt.Sprintf("Автоматически одобрено ожидающих пользователей: %d.", approved), nil)
		return
	}
	if nowEnabled && revoked > 0 {
		b.sendMessage(ctx, chatID, fmt.Sprintf("Возвращено в ожидание одобрения (не одобрены вручную): %d.", revoked), nil)
	}
}

// --- rename state ---

func (b *Bot) setRename(adminID int64, pcID string) {
	b.renameMu.Lock()
	defer b.renameMu.Unlock()
	b.renames[adminID] = pcID
}

func (b *Bot) clearRename(adminID int64) bool {
	b.renameMu.Lock()
	defer b.renameMu.Unlock()
	_, ok := b.renames[adminID]
	delete(b.renames, adminID)
	return ok
}

func (b *Bot) consumeRename(ctx context.Context, msg *telegram.Message, text string) bool {
	b.renameMu.Lock()
	pcID, ok := b.renames[msg.From.ID]
	if ok {
		delete(b.renames, msg.From.ID)
	}
	b.renameMu.Unlock()
	if !ok {
		return false
	}
	if strings.TrimSpace(text) == "" {
		b.sendMessage(ctx, msg.Chat.ID, "Имя не может быть пустым. Повторите переименование из меню.", nil)
		return true
	}
	if _, err := b.devices.RenameNode(ctx, msg.From.ID, pcID, text, b.now().UTC()); err != nil {
		b.sendMessage(ctx, msg.Chat.ID, "Не удалось переименовать ПК: "+err.Error(), nil)
		return true
	}
	b.sendMessage(ctx, msg.Chat.ID, "ПК переименован: "+strings.TrimSpace(text), nil)
	return true
}

var _ = errors.Is
var _ = time.Now
