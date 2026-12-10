// Package claude wraps the Anthropic Go SDK for one job: a structured call that returns JSON
// matching a schema, with prompt caching on system blocks, cost accounting and a hard budget.
//
// Structured output is produced by a single client tool whose input_schema is the requested
// schema. Claude Opus 5.5 and Sonnet 5.5 reject forced tool_choice ("tool"/"any" => 400), so the
// tool is offered with tool_choice auto + disable_parallel_tool_use and an explicit instruction;
// if Claude answers without calling it, the call is retried once with a firmer nudge.
package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"

	"jobpilot/internal/aiusage"
)

// Usage is one call's token usage and cost (shared with internal/budget).
type Usage = aiusage.Usage

// Recorder persists usage and reports total spend (implemented by budget.Ledger).
type Recorder interface {
	Record(ctx context.Context, u Usage) error
	Spent(ctx context.Context) (float64, error)
}

var (
	// ErrBudgetExceeded: recorded spend has reached the budget; no call was made.
	ErrBudgetExceeded = errors.New("claude: AI budget exceeded")
	// ErrNoToolUse: Claude answered without calling the output tool (after a retry).
	ErrNoToolUse = errors.New("claude: response has no tool_use block")
	// ErrRefusal: Claude declined the request (stop_reason "refusal").
	ErrRefusal = errors.New("claude: request refused")
	// ErrTruncated: max_tokens was hit before the tool call completed.
	ErrTruncated = errors.New("claude: output truncated at max_tokens")
	// ErrBadOutput: the tool input did not unmarshal into the destination.
	ErrBadOutput = errors.New("claude: tool input does not match output type")
)

// SystemBlock is one system prompt block; Cache=true puts a cache_control breakpoint on it
// (ephemeral, 5 min). Put stable content (master CV, rules) first and cache it.
type SystemBlock struct {
	Text  string
	Cache bool
}

// Request describes one structured call.
type Request struct {
	Model           string
	Purpose         string // match|cv_generate|cv_refine|cv_shorten (recorded in ai_usage)
	VacancyID       int64  // internal vacancies.id, 0 = none
	System          []SystemBlock
	User            string
	ToolName        string
	ToolDescription string
	Schema          map[string]any // JSON schema of the tool input (type object)
	MaxTokens       int            // default 16000
	Effort          string         // optional: low|medium|high|xhigh|max (output_config.effort)
}

// Client is safe for concurrent use.
type Client struct {
	api     anthropic.Client
	rec     Recorder
	budget  float64
	service string
	timeout time.Duration
	logger  *slog.Logger
}

// Option configures a Client.
type Option func(*settings)

type settings struct {
	baseURL    string
	timeout    time.Duration
	maxRetries int
	logger     *slog.Logger
	httpClient *http.Client
}

// WithBaseURL points the SDK at another endpoint (tests, proxies).
func WithBaseURL(u string) Option { return func(s *settings) { s.baseURL = u } }

// WithTimeout sets the per-attempt request timeout (default 5m).
func WithTimeout(d time.Duration) Option { return func(s *settings) { s.timeout = d } }

// WithMaxRetries sets SDK retries on 408/409/429/5xx/overloaded (default 4, with backoff).
func WithMaxRetries(n int) Option { return func(s *settings) { s.maxRetries = n } }

// WithLogger sets the logger (default slog.Default()).
func WithLogger(l *slog.Logger) Option { return func(s *settings) { s.logger = l } }

// WithHTTPClient sets the HTTP client.
func WithHTTPClient(h *http.Client) Option { return func(s *settings) { s.httpClient = h } }

// New creates a client. rec may be nil (no recording, no budget check). service is stored
// in every Usage (e.g. "matcher", "cveditor").
func New(apiKey string, rec Recorder, budgetUSD float64, service string, opts ...Option) *Client {
	s := settings{timeout: 5 * time.Minute, maxRetries: 4, logger: slog.Default()}
	for _, o := range opts {
		o(&s)
	}
	ropts := []option.RequestOption{
		option.WithAPIKey(apiKey),
		option.WithMaxRetries(s.maxRetries),
	}
	if s.baseURL != "" {
		ropts = append(ropts, option.WithBaseURL(s.baseURL))
	}
	if s.httpClient != nil {
		ropts = append(ropts, option.WithHTTPClient(s.httpClient))
	}
	return &Client{
		api:     anthropic.NewClient(ropts...),
		rec:     rec,
		budget:  budgetUSD,
		service: service,
		timeout: s.timeout,
		logger:  s.logger,
	}
}

const defaultMaxTokens = 16000

// Structured runs one structured call and unmarshals the tool input into out.
// The returned Usage covers all attempts (summed); every API response is recorded,
// including ones whose output fails to parse.
func (c *Client) Structured(ctx context.Context, r Request, out any) (Usage, error) {
	total := Usage{Service: c.service, Purpose: r.Purpose, Model: r.Model, VacancyID: r.VacancyID}
	if r.ToolName == "" || r.Schema == nil {
		return total, errors.New("claude: ToolName and Schema are required")
	}
	const attempts = 2
	for attempt := 1; attempt <= attempts; attempt++ {
		if err := c.checkBudget(ctx); err != nil {
			return total, err
		}
		params := buildParams(r, attempt > 1)
		resp, err := c.api.Messages.New(ctx, params, option.WithRequestTimeout(c.timeout))
		if err != nil {
			return total, fmt.Errorf("claude: %s call: %w", r.Purpose, err)
		}
		u := c.usageOf(r, resp)
		c.record(ctx, u)
		total.InputTokens += u.InputTokens
		total.OutputTokens += u.OutputTokens
		total.CacheReadTokens += u.CacheReadTokens
		total.CacheWriteTokens += u.CacheWriteTokens
		total.CostUSD += u.CostUSD

		input, found := toolInput(resp, r.ToolName)
		switch {
		case resp.StopReason == anthropic.StopReasonRefusal:
			return total, fmt.Errorf("%w: category=%q %s", ErrRefusal, resp.StopDetails.Category, resp.StopDetails.Explanation)
		case resp.StopReason == anthropic.StopReasonMaxTokens:
			return total, fmt.Errorf("%w (max_tokens=%d)", ErrTruncated, params.MaxTokens)
		case !found:
			c.logger.WarnContext(ctx, "claude: no tool call in response", "purpose", r.Purpose, "model", r.Model, "attempt", attempt, "stop_reason", string(resp.StopReason))
			continue
		}
		if err := json.Unmarshal(input, out); err != nil {
			return total, fmt.Errorf("%w: %v", ErrBadOutput, err)
		}
		return total, nil
	}
	return total, ErrNoToolUse
}

func (c *Client) checkBudget(ctx context.Context) error {
	if c.rec == nil {
		return nil
	}
	spent, err := c.rec.Spent(ctx)
	if err != nil {
		return fmt.Errorf("claude: read AI spend: %w", err)
	}
	if spent >= c.budget {
		return fmt.Errorf("%w: spent $%.4f of $%.2f", ErrBudgetExceeded, spent, c.budget)
	}
	return nil
}

func (c *Client) record(ctx context.Context, u Usage) {
	c.logger.InfoContext(ctx, "claude usage", "service", u.Service, "purpose", u.Purpose, "model", u.Model,
		"vacancy_id", u.VacancyID, "input", u.InputTokens, "output", u.OutputTokens,
		"cache_read", u.CacheReadTokens, "cache_write", u.CacheWriteTokens, "cost_usd", u.CostUSD)
	if c.rec == nil {
		return
	}
	// Record even if the caller's ctx was cancelled after the response arrived.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := c.rec.Record(rctx, u); err != nil {
		c.logger.ErrorContext(ctx, "claude: record usage failed", "err", err, "cost_usd", u.CostUSD)
	}
}

func (c *Client) usageOf(r Request, resp *anthropic.Message) Usage {
	model := r.Model
	if resp.Model != "" {
		model = string(resp.Model)
	}
	in := int(resp.Usage.InputTokens)
	outT := int(resp.Usage.OutputTokens)
	cr := int(resp.Usage.CacheReadInputTokens)
	cw := int(resp.Usage.CacheCreationInputTokens)
	return Usage{
		Service: c.service, Purpose: r.Purpose, Model: model, VacancyID: r.VacancyID,
		InputTokens: in, OutputTokens: outT, CacheReadTokens: cr, CacheWriteTokens: cw,
		CostUSD: Cost(model, in, outT, cr, cw),
	}
}

func toolInput(resp *anthropic.Message, name string) (json.RawMessage, bool) {
	for _, b := range resp.Content {
		if b.Type == "tool_use" && b.Name == name {
			return b.Input, true
		}
	}
	return nil, false
}

func buildParams(r Request, nudge bool) anthropic.MessageNewParams {
	maxTokens := r.MaxTokens
	if maxTokens <= 0 {
		maxTokens = defaultMaxTokens
	}
	system := make([]anthropic.TextBlockParam, 0, len(r.System))
	for _, b := range r.System {
		tb := anthropic.TextBlockParam{Text: b.Text}
		if b.Cache {
			tb.CacheControl = anthropic.NewCacheControlEphemeralParam()
		}
		system = append(system, tb)
	}
	user := r.User + fmt.Sprintf("\n\nReturn your answer by calling the `%s` tool exactly once.", r.ToolName)
	if nudge {
		user += " Do not answer in plain text: your previous reply did not call the tool. Call it now."
	}
	tool := anthropic.ToolParam{
		Name:        r.ToolName,
		InputSchema: schemaParam(r.Schema),
	}
	if r.ToolDescription != "" {
		tool.Description = anthropic.String(r.ToolDescription)
	}
	p := anthropic.MessageNewParams{
		Model:     anthropic.Model(r.Model),
		MaxTokens: int64(maxTokens),
		System:    system,
		Messages:  []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(user))},
		Tools:     []anthropic.ToolUnionParam{{OfTool: &tool}},
		ToolChoice: anthropic.ToolChoiceUnionParam{OfAuto: &anthropic.ToolChoiceAutoParam{
			DisableParallelToolUse: anthropic.Bool(true),
		}},
	}
	if r.Effort != "" {
		p.OutputConfig = anthropic.OutputConfigParam{Effort: anthropic.OutputConfigEffort(r.Effort)}
	}
	return p
}

// schemaParam maps a JSON schema object onto the SDK's input schema (properties/required typed,
// everything else e.g. additionalProperties, $defs passed through).
func schemaParam(s map[string]any) anthropic.ToolInputSchemaParam {
	p := anthropic.ToolInputSchemaParam{ExtraFields: map[string]any{}}
	for k, v := range s {
		switch k {
		case "type":
			// always "object"
		case "properties":
			p.Properties = v
		case "required":
			switch req := v.(type) {
			case []string:
				p.Required = req
			case []any:
				for _, x := range req {
					if str, ok := x.(string); ok {
						p.Required = append(p.Required, str)
					}
				}
			}
		default:
			p.ExtraFields[k] = v
		}
	}
	return p
}
