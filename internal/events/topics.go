// Package events is the Postgres-backed event bus shared by all services.
// This file is the CONTRACT: topics, consumers and payloads. Keep it stable.
package events

// Topics.
const (
	// TopicVacanciesSynced: syncer -> matcher. A batch of vacancies with full details is ready to score.
	TopicVacanciesSynced = "vacancies.synced"
	// TopicMatchApproved: matcher -> sender. Score >= threshold; send the card to Telegram.
	TopicMatchApproved = "match.approved"
	// TopicCVRequested: sender -> cv-editor. User pressed "Prepare CV" or sent refine feedback.
	TopicCVRequested = "cv.requested"
	// TopicCVReady: cv-editor -> sender. A new CV version (PDF) is ready for review.
	TopicCVReady = "cv.ready"
	// TopicCVFailed: cv-editor -> sender. Generation failed after retries; tell the user.
	TopicCVFailed = "cv.failed"
)

// Consumer names (one delivery row per consumer per event).
const (
	ConsumerMatcher  = "matcher"
	ConsumerSender   = "sender"
	ConsumerCVEditor = "cv-editor"
)

// Subscriptions maps a topic to the consumers that receive it. Publish fans out using this map.
var Subscriptions = map[string][]string{
	TopicVacanciesSynced: {ConsumerMatcher},
	TopicMatchApproved:   {ConsumerSender},
	TopicCVRequested:     {ConsumerCVEditor},
	TopicCVReady:         {ConsumerSender},
	TopicCVFailed:        {ConsumerSender},
}

// VacanciesSynced payload.
type VacanciesSynced struct {
	SyncRunID  int64   `json:"sync_run_id"`
	VacancyIDs []int64 `json:"vacancy_ids"` // internal vacancies.id
}

// MatchApproved payload.
type MatchApproved struct {
	MatchID   int64 `json:"match_id"`
	VacancyID int64 `json:"vacancy_id"`
	Score     int   `json:"score"`
}

// CVRequested payload. Feedback empty and BaseVersionID 0 => first version.
type CVRequested struct {
	VacancyID     int64  `json:"vacancy_id"`
	BaseVersionID int64  `json:"base_version_id,omitempty"`
	Feedback      string `json:"feedback,omitempty"`
	ChatID        int64  `json:"chat_id"`
	ReplyTo       int64  `json:"reply_to_message_id,omitempty"` // telegram message to thread the answer under
}

// CVReady payload.
type CVReady struct {
	VacancyID   int64 `json:"vacancy_id"`
	CVVersionID int64 `json:"cv_version_id"`
	Version     int   `json:"version"`
	ChatID      int64 `json:"chat_id"`
	ReplyTo     int64 `json:"reply_to_message_id,omitempty"`
}

// CVFailed payload.
type CVFailed struct {
	VacancyID int64  `json:"vacancy_id"`
	Error     string `json:"error"`
	ChatID    int64  `json:"chat_id"`
	ReplyTo   int64  `json:"reply_to_message_id,omitempty"`
}
