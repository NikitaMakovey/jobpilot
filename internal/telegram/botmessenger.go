package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

// BotMessenger implements Messenger on top of github.com/go-telegram/bot.
// It retries on 429 (honouring retry_after) and falls back to plain, truncated
// text when Telegram rejects a message or caption as too long.
type BotMessenger struct {
	Bot        *bot.Bot
	Logger     *slog.Logger
	MaxRetries int           // 429 retries per call (default 3)
	MaxWait    time.Duration // cap for a single retry_after wait (default 2m)
}

var _ Messenger = (*BotMessenger)(nil)

func (m *BotMessenger) logger() *slog.Logger {
	if m.Logger != nil {
		return m.Logger
	}
	return slog.Default()
}

// withRetry runs f, retrying on Telegram 429 after retry_after seconds.
func (m *BotMessenger) withRetry(ctx context.Context, f func() error) error {
	retries := m.MaxRetries
	if retries <= 0 {
		retries = 3
	}
	maxWait := m.MaxWait
	if maxWait <= 0 {
		maxWait = 2 * time.Minute
	}
	for attempt := 0; ; attempt++ {
		err := f()
		var tm *bot.TooManyRequestsError
		if err == nil || !errors.As(err, &tm) || attempt >= retries {
			return err
		}
		wait := time.Duration(tm.RetryAfter) * time.Second
		if wait <= 0 {
			wait = time.Second
		}
		if wait > maxWait {
			wait = maxWait
		}
		m.logger().Warn("telegram: rate limited", "retry_after", wait, "attempt", attempt+1)
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

func replyParams(id int64) *models.ReplyParameters {
	if id == 0 {
		return nil
	}
	return &models.ReplyParameters{MessageID: int(id), AllowSendingWithoutReply: true}
}

func inlineMarkup(kb Keyboard) *models.InlineKeyboardMarkup {
	rows := make([][]models.InlineKeyboardButton, 0, len(kb))
	for _, r := range kb {
		row := make([]models.InlineKeyboardButton, 0, len(r))
		for _, b := range r {
			row = append(row, models.InlineKeyboardButton{Text: b.Text, CallbackData: b.Data, URL: b.URL})
		}
		rows = append(rows, row)
	}
	return &models.InlineKeyboardMarkup{InlineKeyboard: rows}
}

func messageMarkup(kb Keyboard, force bool, placeholder string) models.ReplyMarkup {
	if len(kb) > 0 {
		return inlineMarkup(kb)
	}
	if force {
		return &models.ForceReply{ForceReply: true, InputFieldPlaceholder: truncRunes(placeholder, 64)}
	}
	return nil
}

func isTooLong(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "too long")
}

func isNotModified(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "message is not modified")
}

func (m *BotMessenger) SendMessage(ctx context.Context, msg Message) (int64, error) {
	p := &bot.SendMessageParams{
		ChatID:          msg.ChatID,
		Text:            msg.Text,
		ParseMode:       models.ParseModeHTML,
		ReplyParameters: replyParams(msg.ReplyTo),
		ReplyMarkup:     messageMarkup(msg.Keyboard, msg.ForceReply, msg.Placeholder),
	}
	if msg.DisablePreview {
		p.LinkPreviewOptions = &models.LinkPreviewOptions{IsDisabled: bot.True()}
	}
	var res *models.Message
	send := func() error {
		r, err := m.Bot.SendMessage(ctx, p)
		res = r
		return err
	}
	err := m.withRetry(ctx, send)
	if isTooLong(err) {
		m.logger().Warn("telegram: message too long, sending plain truncated text", "len", len([]rune(msg.Text)))
		p.Text = truncRunes(htmlToPlain(msg.Text), MaxMessageRunes-100)
		p.ParseMode = ""
		err = m.withRetry(ctx, send)
	}
	if err != nil {
		return 0, fmt.Errorf("telegram: send message: %w", err)
	}
	return int64(res.ID), nil
}

func (m *BotMessenger) SendDocument(ctx context.Context, d Document) (int64, error) {
	name := d.Filename
	if name == "" {
		name = filepath.Base(d.Path)
	}
	if _, err := os.Stat(d.Path); err != nil {
		return 0, fmt.Errorf("telegram: document %s: %w", d.Path, err)
	}
	p := &bot.SendDocumentParams{
		ChatID:          d.ChatID,
		Caption:         d.Caption,
		ParseMode:       models.ParseModeHTML,
		ReplyParameters: replyParams(d.ReplyTo),
	}
	if len(d.Keyboard) > 0 {
		p.ReplyMarkup = inlineMarkup(d.Keyboard)
	}
	var res *models.Message
	send := func() error {
		f, err := os.Open(d.Path) // reopen per attempt: the reader is consumed by the upload
		if err != nil {
			return err
		}
		defer f.Close()
		p.Document = &models.InputFileUpload{Filename: name, Data: f}
		r, err := m.Bot.SendDocument(ctx, p)
		res = r
		return err
	}
	err := m.withRetry(ctx, send)
	if isTooLong(err) {
		p.Caption = truncRunes(htmlToPlain(d.Caption), MaxCaptionRunes-20)
		p.ParseMode = ""
		err = m.withRetry(ctx, send)
	}
	if err != nil {
		return 0, fmt.Errorf("telegram: send document: %w", err)
	}
	return int64(res.ID), nil
}

func (m *BotMessenger) EditMarkup(ctx context.Context, chatID, messageID int64, kb Keyboard) error {
	p := &bot.EditMessageReplyMarkupParams{
		ChatID:      chatID,
		MessageID:   int(messageID),
		ReplyMarkup: inlineMarkup(kb), // empty inline_keyboard removes the buttons
	}
	err := m.withRetry(ctx, func() error {
		_, err := m.Bot.EditMessageReplyMarkup(ctx, p)
		return err
	})
	if err != nil && !isNotModified(err) {
		return fmt.Errorf("telegram: edit markup: %w", err)
	}
	return nil
}

func (m *BotMessenger) AnswerCallback(ctx context.Context, callbackID, text string) error {
	_, err := m.Bot.AnswerCallbackQuery(ctx, &bot.AnswerCallbackQueryParams{
		CallbackQueryID: callbackID,
		Text:            truncRunes(text, 190),
	})
	if err != nil {
		return fmt.Errorf("telegram: answer callback: %w", err)
	}
	return nil
}

// FromUpdate converts a go-telegram update into the transport-independent types.
// At most one of the results is non-nil. Edited messages, channel posts etc. are ignored.
func FromUpdate(u *models.Update) (*Callback, *Incoming) {
	if u == nil {
		return nil, nil
	}
	if cq := u.CallbackQuery; cq != nil {
		c := &Callback{ID: cq.ID, FromID: cq.From.ID, Data: cq.Data}
		switch {
		case cq.Message.Message != nil:
			c.ChatID = cq.Message.Message.Chat.ID
			c.MessageID = int64(cq.Message.Message.ID)
		case cq.Message.InaccessibleMessage != nil:
			c.ChatID = cq.Message.InaccessibleMessage.Chat.ID
			c.MessageID = int64(cq.Message.InaccessibleMessage.MessageID)
		}
		return c, nil
	}
	if msg := u.Message; msg != nil {
		in := &Incoming{ChatID: msg.Chat.ID, MessageID: int64(msg.ID), Text: msg.Text}
		if in.Text == "" {
			in.Text = msg.Caption
		}
		if msg.From != nil {
			in.FromID = msg.From.ID
		}
		if msg.ReplyToMessage != nil {
			in.ReplyTo = int64(msg.ReplyToMessage.ID)
		}
		return nil, in
	}
	return nil, nil
}

// BotCommands is the command menu registered with SetMyCommands.
var BotCommands = []models.BotCommand{
	{Command: "start", Description: "Справка"},
	{Command: "stats", Description: "Статистика конвейера"},
	{Command: "queue", Description: "Очередь на отклик"},
	{Command: "deferred", Description: "Отложенные вакансии"},
	{Command: "sync", Description: "Запросить синхронизацию"},
	{Command: "budget", Description: "Расход AI и лимиты Hirify"},
	{Command: "applied", Description: "Отметить отклик: /applied <id>"},
	{Command: "reveal", Description: "Повторить получение контактов: /reveal <id>"},
}
