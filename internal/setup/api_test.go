package setup

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const (
	testAnthropicKey = "sk-ant-api03-TESTKEYTESTKEYTESTKEY"
	testTGToken      = "123456789:AAEtesttokentesttokentesttoken_xyz"
	testHirifyKey    = "hk_live_TESTHIRIFYKEY0001"
)

// fakeServices serves Anthropic, Telegram and Hirify endpoints on one httptest server.
type fakeServices struct {
	updates     string // JSON array for getUpdates
	conflict    bool
	sent        []string
	previewBody map[string]any
}

func (f *fakeServices) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != testAnthropicKey || r.Header.Get("anthropic-version") != "2023-06-01" {
			w.WriteHeader(401)
			io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`)
			return
		}
		io.WriteString(w, `{"data":[{"id":"claude-sonnet-5-5"},{"id":"claude-opus-5-5"}],"has_more":false}`)
	})
	mux.HandleFunc("POST /{bot}/{method}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("bot") != "bot"+testTGToken {
			w.WriteHeader(401)
			io.WriteString(w, `{"ok":false,"error_code":401,"description":"Unauthorized"}`)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch r.PathValue("method") {
		case "getMe":
			io.WriteString(w, `{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"Jobs","username":"my_jobs_bot"}}`)
		case "getUpdates":
			if f.conflict {
				w.WriteHeader(409)
				io.WriteString(w, `{"ok":false,"error_code":409,"description":"Conflict: terminated by other getUpdates request"}`)
				return
			}
			io.WriteString(w, `{"ok":true,"result":`+f.updates+`}`)
		case "getChat":
			io.WriteString(w, `{"ok":true,"result":{"id":555,"type":"private","first_name":"Alex","username":"alex"}}`)
		case "sendMessage":
			f.sent = append(f.sent, body["text"].(string))
			io.WriteString(w, `{"ok":true,"result":{}}`)
		default:
			w.WriteHeader(404)
		}
	})
	auth := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("Authorization") != "Bearer "+testHirifyKey {
			w.WriteHeader(401)
			io.WriteString(w, `{"ok":false,"error":{"code":"unauthorized","message":"bad key"}}`)
			return false
		}
		return true
	}
	mux.HandleFunc("GET /api/agent/me", func(w http.ResponseWriter, r *http.Request) {
		if auth(w, r) {
			io.WriteString(w, `{"ok":true,"data":{"plan":"pro","plan_expires_at":"2027-01-01T00:00:00Z","quota":{"read":{"limit":1000,"used":1,"remaining":999},"reveal":{"used":0,"remaining":200}}},"meta":{}}`)
		}
	})
	mux.HandleFunc("GET /api/agent/feeds", func(w http.ResponseWriter, r *http.Request) {
		if auth(w, r) {
			io.WriteString(w, `{"ok":true,"data":[{"id":11,"name":"Go backend","is_active":true,"criteria":{"skills":["go"],"grade":[],"search":null,"excluded_grade":["junior"],"exclude_nice_to_have":false}}],"meta":{}}`)
		}
	})
	mux.HandleFunc("POST /api/agent/filters/preview", func(w http.ResponseWriter, r *http.Request) {
		if auth(w, r) {
			_ = json.NewDecoder(r.Body).Decode(&f.previewBody)
			total := 100
			if fl, _ := f.previewBody["filters"].(map[string]any); fl["period"] == "week" {
				total = 25
			}
			b, _ := json.Marshal(map[string]any{"ok": true, "data": []any{}, "meta": map[string]any{"total": total}})
			w.Write(b)
		}
	})
	return mux
}

func newTestAPI(t *testing.T, f *fakeServices) (*HTTPAPI, string) {
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	return &HTTPAPI{Client: srv.Client(), AnthropicURL: srv.URL, TelegramURL: srv.URL}, srv.URL
}

func TestHTTPAPI(t *testing.T) {
	f := &fakeServices{updates: `[{"update_id":5,"message":{"date":100,"text":"/start","chat":{"id":555,"type":"private","first_name":"Alex"}}}]`}
	api, base := newTestAPI(t, f)
	ctx := context.Background()

	info, err := api.AnthropicCheck(ctx, testAnthropicKey)
	if err != nil || len(info.Models) != 2 {
		t.Fatalf("anthropic ok: %v %v", info, err)
	}
	_, err = api.AnthropicCheck(ctx, "sk-ant-wrongwrongwrong")
	if !errors.Is(err, ErrUnauthorized) || strings.Contains(err.Error(), "wrongwrong") {
		t.Fatalf("anthropic bad key: %v", err)
	}

	me, err := api.TelegramMe(ctx, testTGToken)
	if err != nil || me.Username != "my_jobs_bot" {
		t.Fatalf("getMe: %+v %v", me, err)
	}
	_, err = api.TelegramMe(ctx, "1:wrong")
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("getMe bad: %v", err)
	}
	ups, err := api.TelegramUpdates(ctx, testTGToken, 0, 0)
	if err != nil || len(ups) != 1 || ups[0].Message.Chat.ID != 555 {
		t.Fatalf("getUpdates: %+v %v", ups, err)
	}
	f.conflict = true
	if _, err := api.TelegramUpdates(ctx, testTGToken, 0, 0); !errors.Is(err, ErrConflict) {
		t.Fatalf("409: %v", err)
	}
	if err := api.TelegramSend(ctx, testTGToken, 555, "hi"); err != nil || len(f.sent) != 1 {
		t.Fatalf("send: %v", err)
	}

	acc, err := api.HirifyMe(ctx, base, testHirifyKey)
	if err != nil || acc.Plan != "pro" || acc.Read.Remaining != 999 || acc.Reveal.Limit != nil {
		t.Fatalf("hirify me: %+v %v", acc, err)
	}
	if d := describeHirify(acc); !strings.Contains(d, "999 из 1000") || !strings.Contains(d, "2027-01-01") {
		t.Errorf("describe: %s", d)
	}
	_, err = api.HirifyMe(ctx, base, "hk_wrong_key_123")
	if !errors.Is(err, ErrUnauthorized) || strings.Contains(err.Error(), "hk_wrong_key_123") {
		t.Fatalf("hirify bad: %v", err)
	}
	feeds, err := api.HirifyFeeds(ctx, base, testHirifyKey)
	if err != nil || len(feeds) != 1 || feeds[0].ID != 11 {
		t.Fatalf("feeds: %+v %v", feeds, err)
	}
	total, err := api.HirifyPreviewTotal(ctx, base, testHirifyKey, map[string]string{"skills": "go", "period": "week"})
	if err != nil || total != 25 || f.previewBody["mode"] != "compact" || f.previewBody["per_page"] != float64(1) {
		t.Fatalf("preview: %d %v %v", total, err, f.previewBody)
	}
}

func TestTransportErrorDoesNotLeakToken(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // connection refused
	api := &HTTPAPI{TelegramURL: url}
	_, err := api.TelegramMe(context.Background(), testTGToken)
	if err == nil {
		t.Fatal("want error")
	}
	if strings.Contains(err.Error(), "testtoken") {
		t.Fatalf("token leaked: %v", err)
	}
}
