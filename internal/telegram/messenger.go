// Package telegram is the sender service: it turns pipeline events into Telegram
// messages for the single configured chat and turns button presses / replies into
// pipeline events. Every message about a vacancy is threaded as a reply to that
// vacancy's card, and every open question (ForceReply) is tracked in pending_inputs,
// so answers never mix between vacancies.
//
// The Telegram transport is behind the small Messenger interface; BotMessenger is the
// go-telegram/bot implementation, tests use a fake.
package telegram

import "context"

// Button is one inline keyboard button. Exactly one of Data (callback) or URL is used.
type Button struct {
	Text string
	Data string
	URL  string
}

// Keyboard is an inline keyboard (rows of buttons). nil/empty means "no buttons".
type Keyboard [][]Button

// Message is an outgoing text message. Text is Telegram HTML (already escaped).
type Message struct {
	ChatID         int64
	Text           string
	ReplyTo        int64 // message id to reply to; 0 = none
	Keyboard       Keyboard
	ForceReply     bool   // ask the client to open a reply to this message (ignored if Keyboard is set)
	Placeholder    string // ForceReply input placeholder
	DisablePreview bool
}

// Document is an outgoing file. Caption is Telegram HTML.
type Document struct {
	ChatID   int64
	Path     string // local file to upload
	Filename string // name shown in Telegram; defaults to the base name of Path
	Caption  string
	ReplyTo  int64
	Keyboard Keyboard
}

// Messenger is everything the service needs from Telegram.
type Messenger interface {
	SendMessage(ctx context.Context, m Message) (messageID int64, err error)
	SendDocument(ctx context.Context, d Document) (messageID int64, err error)
	// EditMarkup replaces the inline keyboard of a message; an empty kb removes it.
	EditMarkup(ctx context.Context, chatID, messageID int64, kb Keyboard) error
	// AnswerCallback stops the button spinner; text (optional) is shown as a toast.
	AnswerCallback(ctx context.Context, callbackID, text string) error
}

// Callback is a pressed inline button, transport-independent.
type Callback struct {
	ID        string
	ChatID    int64
	MessageID int64 // message carrying the button
	FromID    int64
	Data      string
}

// Incoming is a text message from the user, transport-independent.
type Incoming struct {
	ChatID    int64
	MessageID int64
	ReplyTo   int64 // id of the message this one replies to; 0 = not a reply
	FromID    int64
	Text      string
}
