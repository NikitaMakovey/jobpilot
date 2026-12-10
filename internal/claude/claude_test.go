package claude

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type fakeRec struct {
	mu    sync.Mutex
	spent float64
	recs  []Usage
}

func (f *fakeRec) Record(_ context.Context, u Usage) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recs = append(f.recs, u)
	f.spent += u.CostUSD
	return nil
}

func (f *fakeRec) Spent(context.Context) (float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.spent, nil
}

func approx(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestCost(t *testing.T) {
	tests := []struct {
		model           string
		in, out, cr, cw int
		want            float64
	}{
		{"claude-opus-5-5", 1_000_000, 0, 0, 0, 4.00},
		{"claude-opus-5-5", 0, 1_000_000, 0, 0, 20.00},
		{"claude-opus-5-5", 0, 0, 1_000_000, 0, 0.20},
		{"claude-opus-5-5", 0, 0, 0, 1_000_000, 5.00},
		{"claude-sonnet-5-5", 2000, 500, 10000, 0, (2000*2.0 + 500*10.0 + 10000*0.10) / 1e6},
		{"claude-sonnet-5-5", 0, 0, 0, 1_000_000, 2.50},
		{"claude-haiku-5-5", 100_000, 1_000_000, 0, 0, 0.01 + 0.50},
		{"claude-haiku-5-5", 200_000, 1000, 0, 0, (200_000*0.50 + 1000*2.50) / 1e6}, // long-prompt tier
		{"claude-sonnet-5-5-20261201", 1_000_000, 0, 0, 0, 2.00},                    // prefix match
		{"claude-unknown-9", 1_000_000, 1_000_000, 0, 0, 24.00},                     // fallback = most expensive (opus)
	}
	for _, tt := range tests {
		if got := Cost(tt.model, tt.in, tt.out, tt.cr, tt.cw); !approx(got, tt.want) {
			t.Errorf("Cost(%s,%d,%d,%d,%d) = %v, want %v", tt.model, tt.in, tt.out, tt.cr, tt.cw, got, tt.want)
		}
	}
}

type matchOut struct {
	Score   int    `json:"score"`
	Comment string `json:"comment"`
}

func toolUseResp(input string) string {
	return `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-5-5",
"content":[{"type":"thinking","thinking":"","signature":"sig"},{"type":"tool_use","id":"toolu_1","name":"submit_match","input":` + input + `}],
"stop_reason":"tool_use","stop_sequence":null,
"usage":{"input_tokens":1200,"output_tokens":300,"cache_read_input_tokens":8000,"cache_creation_input_tokens":0}}`
}

const textResp = `{"id":"msg_0","type":"message","role":"assistant","model":"claude-sonnet-5-5",
"content":[{"type":"text","text":"Score 80"}],"stop_reason":"end_turn","stop_sequence":null,
"usage":{"input_tokens":1000,"output_tokens":10,"cache_read_input_tokens":0,"cache_creation_input_tokens":9000}}`

func fakeAPI(t *testing.T, responses ...string) (*httptest.Server, *[]map[string]any) {
	t.Helper()
	var mu sync.Mutex
	var bodies []map[string]any
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if r.Header.Get("X-Api-Key") != "sk-test" {
			t.Errorf("api key header = %q", r.Header.Get("X-Api-Key"))
		}
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Errorf("bad request json: %v", err)
		}
		mu.Lock()
		bodies = append(bodies, m)
		resp := responses[min(n, len(responses)-1)]
		n++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(resp))
	}))
	t.Cleanup(srv.Close)
	return srv, &bodies
}

func newClient(srvURL string, rec Recorder, budget float64) *Client {
	return New("sk-test", rec, budget, "matcher",
		WithBaseURL(srvURL), WithMaxRetries(0),
		WithLogger(slog.New(slog.NewJSONHandler(io.Discard, nil))))
}

var schema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"score":   map[string]any{"type": "integer"},
		"comment": map[string]any{"type": "string"},
	},
	"required":             []string{"score", "comment"},
	"additionalProperties": false,
}

func baseReq() Request {
	return Request{
		Model: "claude-sonnet-5-5", Purpose: "match", VacancyID: 77,
		System:   []SystemBlock{{Text: "MASTER CV", Cache: true}, {Text: "vacancy-specific", Cache: false}},
		User:     "Rate this vacancy",
		ToolName: "submit_match", ToolDescription: "Submit the match result", Schema: schema,
		MaxTokens: 4000, Effort: "low",
	}
}

func TestStructuredRequestShapeAndCost(t *testing.T) {
	srv, bodies := fakeAPI(t, toolUseResp(`{"score":82,"comment":"Strong Go fit"}`))
	rec := &fakeRec{}
	c := newClient(srv.URL, rec, 90)
	var out matchOut
	u, err := c.Structured(context.Background(), baseReq(), &out)
	if err != nil {
		t.Fatal(err)
	}
	if out.Score != 82 || out.Comment != "Strong Go fit" {
		t.Errorf("out = %+v", out)
	}
	wantCost := (1200*2.0 + 300*10.0 + 8000*0.10) / 1e6
	if !approx(u.CostUSD, wantCost) || u.InputTokens != 1200 || u.OutputTokens != 300 || u.CacheReadTokens != 8000 {
		t.Errorf("usage = %+v want cost %v", u, wantCost)
	}
	if len(rec.recs) != 1 || rec.recs[0].Service != "matcher" || rec.recs[0].Purpose != "match" || rec.recs[0].VacancyID != 77 || rec.recs[0].Model != "claude-sonnet-5-5" {
		t.Errorf("recorded = %+v", rec.recs)
	}

	b := (*bodies)[0]
	if b["model"] != "claude-sonnet-5-5" || b["max_tokens"].(float64) != 4000 {
		t.Errorf("model/max_tokens = %v %v", b["model"], b["max_tokens"])
	}
	sys := b["system"].([]any)
	if len(sys) != 2 {
		t.Fatalf("system = %v", sys)
	}
	s0, s1 := sys[0].(map[string]any), sys[1].(map[string]any)
	if s0["text"] != "MASTER CV" || s0["cache_control"].(map[string]any)["type"] != "ephemeral" {
		t.Errorf("system[0] = %v", s0)
	}
	if _, ok := s1["cache_control"]; ok {
		t.Errorf("system[1] must not be cached: %v", s1)
	}
	tools := b["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools = %v", tools)
	}
	tool := tools[0].(map[string]any)
	is := tool["input_schema"].(map[string]any)
	if tool["name"] != "submit_match" || tool["description"] != "Submit the match result" ||
		is["type"] != "object" || is["additionalProperties"] != false || len(is["required"].([]any)) != 2 ||
		is["properties"].(map[string]any)["score"] == nil {
		t.Errorf("tool = %v", tool)
	}
	tc := b["tool_choice"].(map[string]any)
	if tc["type"] != "auto" || tc["disable_parallel_tool_use"] != true {
		t.Errorf("tool_choice = %v", tc)
	}
	if oc := b["output_config"].(map[string]any); oc["effort"] != "low" {
		t.Errorf("output_config = %v", oc)
	}
	msgs := b["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("messages = %v", msgs)
	}
	m0 := msgs[0].(map[string]any)
	content := m0["content"].([]any)[0].(map[string]any)
	if m0["role"] != "user" || !strings.HasPrefix(content["text"].(string), "Rate this vacancy") ||
		!strings.Contains(content["text"].(string), "submit_match") {
		t.Errorf("user message = %v", m0)
	}
	if _, ok := b["thinking"]; ok {
		t.Errorf("thinking must not be sent: %v", b["thinking"])
	}
}

func TestStructuredRetriesWhenNoToolCall(t *testing.T) {
	srv, bodies := fakeAPI(t, textResp, toolUseResp(`{"score":61,"comment":"ok"}`))
	rec := &fakeRec{}
	c := newClient(srv.URL, rec, 90)
	var out matchOut
	u, err := c.Structured(context.Background(), baseReq(), &out)
	if err != nil {
		t.Fatal(err)
	}
	if out.Score != 61 || len(*bodies) != 2 || len(rec.recs) != 2 {
		t.Fatalf("out=%+v calls=%d recs=%d", out, len(*bodies), len(rec.recs))
	}
	want := (1000*2.0+10*10.0+9000*2.5)/1e6 + (1200*2.0+300*10.0+8000*0.10)/1e6
	if !approx(u.CostUSD, want) || u.CacheWriteTokens != 9000 || u.InputTokens != 2200 {
		t.Errorf("summed usage = %+v want cost %v", u, want)
	}
	second := (*bodies)[1]["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(second, "did not call the tool") {
		t.Errorf("retry lacks nudge: %q", second)
	}
}

func TestStructuredNoToolAfterRetry(t *testing.T) {
	srv, _ := fakeAPI(t, textResp)
	rec := &fakeRec{}
	_, err := newClient(srv.URL, rec, 90).Structured(context.Background(), baseReq(), &matchOut{})
	if !errors.Is(err, ErrNoToolUse) || len(rec.recs) != 2 {
		t.Fatalf("err=%v recs=%d", err, len(rec.recs))
	}
}

func TestStructuredRecordsOnParseFailure(t *testing.T) {
	srv, _ := fakeAPI(t, toolUseResp(`{"score":"not-a-number","comment":1}`))
	rec := &fakeRec{}
	u, err := newClient(srv.URL, rec, 90).Structured(context.Background(), baseReq(), &matchOut{})
	if !errors.Is(err, ErrBadOutput) {
		t.Fatalf("err = %v", err)
	}
	if len(rec.recs) != 1 || u.CostUSD <= 0 {
		t.Fatalf("usage not recorded on parse failure: recs=%v u=%+v", rec.recs, u)
	}
}

func TestStructuredStopReasons(t *testing.T) {
	tests := []struct {
		name string
		resp string
		want error
	}{
		{"refusal", `{"id":"m","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[],"stop_reason":"refusal","stop_details":{"type":"refusal","category":"cyber","explanation":"x"},"usage":{"input_tokens":10,"output_tokens":0}}`, ErrRefusal},
		{"max_tokens", `{"id":"m","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[{"type":"tool_use","id":"t","name":"submit_match","input":{}}],"stop_reason":"max_tokens","usage":{"input_tokens":10,"output_tokens":4000}}`, ErrTruncated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := fakeAPI(t, tt.resp)
			rec := &fakeRec{}
			_, err := newClient(srv.URL, rec, 90).Structured(context.Background(), baseReq(), &matchOut{})
			if !errors.Is(err, tt.want) || len(rec.recs) != 1 {
				t.Fatalf("err=%v recs=%d", err, len(rec.recs))
			}
		})
	}
}

func TestBudgetExceededMakesNoCall(t *testing.T) {
	srv, bodies := fakeAPI(t, toolUseResp(`{"score":1,"comment":""}`))
	rec := &fakeRec{spent: 90.0}
	_, err := newClient(srv.URL, rec, 90).Structured(context.Background(), baseReq(), &matchOut{})
	if !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("err = %v", err)
	}
	if len(*bodies) != 0 {
		t.Fatalf("API called despite exhausted budget")
	}
}

func TestAPIErrorSurfaced(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"bad"}}`))
	}))
	defer srv.Close()
	rec := &fakeRec{}
	_, err := newClient(srv.URL, rec, 90).Structured(context.Background(), baseReq(), &matchOut{})
	if err == nil || len(rec.recs) != 0 {
		t.Fatalf("err=%v recs=%d", err, len(rec.recs))
	}
	if strings.Contains(err.Error(), "sk-test") {
		t.Fatalf("api key leaked in error: %v", err)
	}
}

func TestSchemaParamRequiredAnySlice(t *testing.T) {
	p := schemaParam(map[string]any{"type": "object", "properties": map[string]any{}, "required": []any{"a", "b"}, "$defs": map[string]any{}})
	if len(p.Required) != 2 || p.ExtraFields["$defs"] == nil {
		t.Errorf("schemaParam = %+v", p)
	}
}
