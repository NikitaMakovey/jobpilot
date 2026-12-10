package hirify

import (
	"encoding/json"
	"time"
)

// Named is a code + localized name pair used for specializations and regions.
type Named struct {
	Code   string `json:"code"`
	Name   string `json:"name"`
	NameEn string `json:"name_en"`
}

// Card is a compact vacancy card returned by search. Cards carry no dates and no contacts.
type Card struct {
	VacancyID        int64           `json:"vacancy_id"`
	Slug             string          `json:"slug"`
	Title            string          `json:"title"`
	CompanyMasked    bool            `json:"company_masked"`
	CanApplyDirectly bool            `json:"can_apply_directly"`
	Skills           []string        `json:"skills"`
	Specializations  []Named         `json:"specializations"`
	Grades           []string        `json:"grades"`
	Regions          []Named         `json:"regions"`
	Cities           []string        `json:"cities"`
	RemoteType       string          `json:"remote_type"`
	WorkFormat       []string        `json:"work_format"`
	Salary           json.RawMessage `json:"salary"` // raw; often null
	VacancyLanguage  string          `json:"vacancy_language"`
	EnglishLevel     string          `json:"english_level"`
	HasApplied       bool            `json:"has_applied"`
	InTracker        bool            `json:"in_tracker"`
	Raw              json.RawMessage `json:"-"` // the card exactly as received
}

// Page is one page of search results.
type Page struct {
	Cards    []Card
	Total    int
	Page     int
	PerPage  int
	LastPage int
	Mode     string
}

// Vacancy is the full vacancy as returned by GET /api/agent/vacancies/{id}.
type Vacancy struct {
	VacancyID               int64           `json:"vacancy_id"`
	ID                      int64           `json:"id"`
	Title                   string          `json:"title"`
	OriginalTitle           string          `json:"original_title"`
	Slug                    string          `json:"slug"`
	URL                     string          `json:"url"`
	Company                 string          `json:"company"`
	CompanyMasked           bool            `json:"company_masked"`
	RemoteType              string          `json:"remote_type"`
	WorkFormat              []string        `json:"work_format"`
	WorkType                string          `json:"work_type"`
	EmployeeType            []string        `json:"employee_type"`
	EnglishLevel            string          `json:"english_level"`
	VacancyLanguage         string          `json:"vacancy_language"`
	Verified                bool            `json:"verified"`
	CanApplyDirectly        bool            `json:"can_apply_directly"`
	CreatedAt               time.Time       `json:"created_at"`
	UpdatedAt               time.Time       `json:"updated_at"`
	Salary                  json.RawMessage `json:"salary"`
	Specializations         []Named         `json:"specializations"`
	Grades                  []string        `json:"grades"`
	Skills                  []string        `json:"skills"`
	Regions                 []Named         `json:"regions"`
	Cities                  []string        `json:"cities"`
	Macroregion             json.RawMessage `json:"macroregion"`
	Description             string          `json:"description"`
	DescriptionFormat       string          `json:"description_format"` // "text" or "html"
	ApplicationInstructions json.RawMessage `json:"application_instructions"`
	SalaryStats             json.RawMessage `json:"salary_stats"`
	Hidden                  bool            `json:"hidden"`
	HiddenReason            json.RawMessage `json:"hidden_reason"`
	HasApplied              bool            `json:"has_applied"`
	ApplicationID           *int64          `json:"application_id"`
	InTracker               bool            `json:"in_tracker"`
	TrackerID               *int64          `json:"tracker_id"`
	Raw                     json.RawMessage `json:"-"` // data object exactly as received
}

// Quota is the metering block returned next to a vacancy read (meta.quota + meta.charged).
type Quota struct {
	Action      string `json:"action"` // e.g. "vacancy_opens"
	Limit       int    `json:"limit"`
	Used        int    `json:"used"`
	Remaining   int    `json:"remaining"`
	UsedByAgent int    `json:"used_by_agent"`
	Charged     bool   `json:"-"` // meta.charged: this read spent an open (false for same-day repeats)
	Known       bool   `json:"-"` // a quota block was present in the response
}

// Exhausted reports whether the server says no opens are left today.
func (q Quota) Exhausted() bool { return q.Known && q.Limit > 0 && q.Remaining <= 0 }

// Allowance is one daily allowance block of GET /api/agent/me (quota.read, quota.reveal, ...).
type Allowance struct {
	Limit     int  `json:"limit"`
	Used      int  `json:"used"`
	Remaining int  `json:"remaining"`
	Known     bool `json:"-"`
}

// Account is GET /api/agent/me. Only the quota blocks are typed; everything else is in Raw.
type Account struct {
	Read     Allowance // vacancy opens
	Reveal   Allowance // contact reveals (scarce)
	Apply    Allowance // applications
	Requests Allowance // data requests per day, when reported
	Raw      json.RawMessage
}
