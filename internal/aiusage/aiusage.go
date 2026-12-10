// Package aiusage holds the Claude usage record shared by internal/claude
// (which produces it; claude.Usage is an alias) and internal/budget (which stores it).
// It exists only to avoid an import cycle between those two packages.
package aiusage

// Usage is one Claude API call's token usage and cost.
type Usage struct {
	Service          string // service name, e.g. "matcher", "cv-editor"
	Purpose          string // match|cv_generate|cv_refine|cv_shorten
	Model            string
	VacancyID        int64 // internal vacancies.id; 0 = none
	InputTokens      int
	OutputTokens     int
	CacheReadTokens  int
	CacheWriteTokens int
	CostUSD          float64
}
