package web

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// QueueItem is one apply_queue row as shown on /queue.
type QueueItem struct {
	ID         int64
	Status     string
	AcceptedAt time.Time
	AppliedAt  *time.Time
	VacancyID  int64
	Title      string
	Company    string
	URL        string // hirify vacancy page
	Score      *int
	Verdict    string
	CVVersion  int
	CVLink     string
	Contacts   []Contact
}

// Deferral is one deferrals row as shown on /queue.
type Deferral struct {
	ID        int64
	CreatedAt time.Time
	Reason    string
	Title     string
	Company   string
	URL       string
	Score     *int
}

// Contact is one flattened field of the reveal payload.
type Contact struct {
	Key   string
	Value string
	Href  string // "" => plain text
}

type queuePage struct {
	Items     []QueueItem
	Deferrals []Deferral
	Counts    map[string]int
	Now       time.Time
}

const listLimit = 500

func (s *Server) loadQueue(ctx context.Context) (*queuePage, error) {
	rows, err := s.Pool.Query(ctx, `
SELECT q.id, q.status, q.accepted_at, q.applied_at,
       v.id, v.title, COALESCE(v.company, ''), COALESCE(v.url, ''), v.contacts,
       m.score, COALESCE(m.verdict, ''),
       c.version, c.public_token, c.pdf_path
FROM apply_queue q
JOIN vacancies v   ON v.id = q.vacancy_id
JOIN cv_versions c ON c.id = q.cv_version_id
LEFT JOIN matches m ON m.vacancy_id = v.id
ORDER BY (q.status = 'todo') DESC, q.accepted_at DESC, q.id DESC
LIMIT $1`, listLimit)
	if err != nil {
		return nil, fmt.Errorf("query apply_queue: %w", err)
	}
	defer rows.Close()
	p := &queuePage{Counts: map[string]int{}, Now: time.Now()}
	for rows.Next() {
		var it QueueItem
		var contacts []byte
		var token, pdfPath string
		if err := rows.Scan(&it.ID, &it.Status, &it.AcceptedAt, &it.AppliedAt,
			&it.VacancyID, &it.Title, &it.Company, &it.URL, &contacts,
			&it.Score, &it.Verdict, &it.CVVersion, &token, &pdfPath); err != nil {
			return nil, fmt.Errorf("scan apply_queue: %w", err)
		}
		it.CVLink = s.CVURL(token, pdfPath)
		it.Contacts = FlattenContacts(contacts)
		p.Counts[it.Status]++
		p.Items = append(p.Items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	drows, err := s.Pool.Query(ctx, `
SELECT d.id, d.created_at, COALESCE(d.reason, ''), v.title, COALESCE(v.company, ''), COALESCE(v.url, ''), m.score
FROM (SELECT DISTINCT ON (vacancy_id) * FROM deferrals ORDER BY vacancy_id, created_at DESC, id DESC) d
JOIN vacancies v ON v.id = d.vacancy_id
LEFT JOIN matches m ON m.vacancy_id = v.id
WHERE v.status = 'deferred'
ORDER BY d.created_at DESC, d.id DESC
LIMIT $1`, listLimit)
	if err != nil {
		return nil, fmt.Errorf("query deferrals: %w", err)
	}
	defer drows.Close()
	for drows.Next() {
		var d Deferral
		if err := drows.Scan(&d.ID, &d.CreatedAt, &d.Reason, &d.Title, &d.Company, &d.URL, &d.Score); err != nil {
			return nil, fmt.Errorf("scan deferrals: %w", err)
		}
		p.Deferrals = append(p.Deferrals, d)
	}
	return p, drows.Err()
}

// CVURL builds the public download link for a CV version.
func (s *Server) CVURL(token, pdfPath string) string {
	return CVURL(s.PublicBaseURL, token, filepath.Base(pdfPath))
}

// CVURL builds "<base>/cv/<token>/<filename>" with each segment escaped. base may be "".
func CVURL(base, token, filename string) string {
	return strings.TrimRight(base, "/") + "/cv/" + url.PathEscape(token) + "/" + url.PathEscape(filename)
}

func (s *Server) handleQueue(w http.ResponseWriter, r *http.Request) {
	p, err := s.loadQueue(r.Context())
	if err != nil {
		s.log().Error("web: load queue", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := queueTmpl.Execute(w, p); err != nil {
		s.log().Error("web: render queue", "err", err)
	}
}

// FlattenContacts turns the (schema-less) Hirify reveal payload into display rows.
// Nested objects become dotted keys; arrays get [i] suffixes. Links are only produced
// for http(s) URLs, emails (mailto:) and @telegram handles.
func FlattenContacts(raw []byte) []Contact {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return []Contact{{Key: "raw", Value: string(raw)}}
	}
	var out []Contact
	var walk func(prefix string, v any)
	walk = func(prefix string, v any) {
		switch t := v.(type) {
		case map[string]any:
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				key := k
				if prefix != "" {
					key = prefix + "." + k
				}
				walk(key, t[k])
			}
		case []any:
			for i, e := range t {
				walk(fmt.Sprintf("%s[%d]", prefix, i), e)
			}
		case nil:
			// skip empty values
		case string:
			if strings.TrimSpace(t) == "" {
				return
			}
			out = append(out, Contact{Key: prefix, Value: t, Href: contactHref(t)})
		default:
			out = append(out, Contact{Key: prefix, Value: fmt.Sprint(t)})
		}
	}
	walk("", v)
	return out
}

func contactHref(s string) string {
	s = strings.TrimSpace(s)
	low := strings.ToLower(s)
	switch {
	case strings.HasPrefix(low, "https://"), strings.HasPrefix(low, "http://"):
		if u, err := url.Parse(s); err == nil && u.Host != "" {
			return u.String()
		}
	case strings.HasPrefix(s, "@") && len(s) > 1 && !strings.ContainsAny(s[1:], " /@?#"):
		return "https://t.me/" + url.PathEscape(s[1:])
	case strings.Count(s, "@") == 1 && !strings.ContainsAny(s, " /:?#") && strings.Index(s, "@") > 0 &&
		strings.Contains(s[strings.Index(s, "@"):], "."):
		return "mailto:" + s
	}
	return ""
}

var queueTmpl = template.Must(template.New("queue").Funcs(template.FuncMap{
	"ts": func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") },
	"tsp": func(t *time.Time) string {
		if t == nil {
			return ""
		}
		return t.UTC().Format("2006-01-02 15:04 UTC")
	},
	"score": func(p *int) string {
		if p == nil {
			return "—"
		}
		return fmt.Sprintf("%d%%", *p)
	},
}).Parse(queueHTML))

const queueHTML = `<!DOCTYPE html>
<html lang="ru">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex, nofollow">
<title>jobpilot — очередь откликов</title>
<style>
 body{font:14px/1.45 system-ui,-apple-system,Segoe UI,Roboto,sans-serif;margin:24px;color:#1f2328;background:#fff}
 h1{font-size:20px;margin:0 0 4px} h2{font-size:16px;margin:28px 0 8px}
 .muted{color:#656d76} table{border-collapse:collapse;width:100%}
 th,td{border-bottom:1px solid #d0d7de;padding:6px 8px;text-align:left;vertical-align:top}
 th{background:#f6f8fa;font-weight:600;white-space:nowrap}
 tr.applied td,tr.dropped td{opacity:.55}
 .status{display:inline-block;padding:1px 8px;border-radius:10px;background:#eef;font-size:12px}
 .status.todo{background:#fff1c2}.status.applied{background:#d1f5d3}.status.dropped{background:#eee}
 ul.contacts{margin:0;padding-left:16px} form{display:inline} button{cursor:pointer;font-size:12px;margin:1px 0}
 .score{font-weight:600}
</style>
</head>
<body>
<h1>Очередь откликов</h1>
<div class="muted">todo: {{index .Counts "todo"}} · applied: {{index .Counts "applied"}} · dropped: {{index .Counts "dropped"}} · {{ts .Now}}</div>

<h2>Принятые вакансии</h2>
{{if .Items}}
<table>
<thead><tr><th>Вакансия</th><th>Компания</th><th>Match</th><th>Принято</th><th>Контакты</th><th>CV</th><th>Статус</th></tr></thead>
<tbody>
{{range .Items}}
<tr class="{{.Status}}">
 <td>{{if .URL}}<a href="{{.URL}}" target="_blank" rel="noopener noreferrer">{{.Title}}</a>{{else}}{{.Title}}{{end}}{{if .Verdict}}<div class="muted">{{.Verdict}}</div>{{end}}</td>
 <td>{{.Company}}</td>
 <td class="score">{{score .Score}}</td>
 <td>{{ts .AcceptedAt}}{{with .AppliedAt}}<div class="muted">applied {{tsp .}}</div>{{end}}</td>
 <td>{{if .Contacts}}<ul class="contacts">{{range .Contacts}}<li><span class="muted">{{.Key}}:</span> {{if .Href}}<a href="{{.Href}}" target="_blank" rel="noopener noreferrer">{{.Value}}</a>{{else}}{{.Value}}{{end}}</li>{{end}}</ul>{{else}}<span class="muted">—</span>{{end}}</td>
 <td><a href="{{.CVLink}}" target="_blank" rel="noopener noreferrer">PDF v{{.CVVersion}}</a></td>
 <td><span class="status {{.Status}}">{{.Status}}</span><br>
  {{if ne .Status "applied"}}<form method="post" action="/queue/{{.ID}}/applied"><button type="submit">✓ applied</button></form>{{end}}
  {{if ne .Status "dropped"}}<form method="post" action="/queue/{{.ID}}/dropped"><button type="submit">✗ drop</button></form>{{end}}
  {{if ne .Status "todo"}}<form method="post" action="/queue/{{.ID}}/todo"><button type="submit">↺ todo</button></form>{{end}}
 </td>
</tr>
{{end}}
</tbody>
</table>
{{else}}<p class="muted">Пока пусто.</p>{{end}}

<h2>Отложенные</h2>
{{if .Deferrals}}
<table>
<thead><tr><th>Когда</th><th>Вакансия</th><th>Компания</th><th>Match</th><th>Причина</th></tr></thead>
<tbody>
{{range .Deferrals}}
<tr>
 <td>{{ts .CreatedAt}}</td>
 <td>{{if .URL}}<a href="{{.URL}}" target="_blank" rel="noopener noreferrer">{{.Title}}</a>{{else}}{{.Title}}{{end}}</td>
 <td>{{.Company}}</td>
 <td class="score">{{score .Score}}</td>
 <td>{{if .Reason}}{{.Reason}}{{else}}<span class="muted">(без ответа)</span>{{end}}</td>
</tr>
{{end}}
</tbody>
</table>
{{else}}<p class="muted">Нет отложенных.</p>{{end}}
</body>
</html>
`
