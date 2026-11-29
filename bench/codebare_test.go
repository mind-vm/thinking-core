package bench

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// bareModel plays the model for the CodeBare arms on overdue_de: each arm
// solved the way it is meant to be used, so a pass proves the tools, the
// carry and the check line up. It records what each call was shown.
type bareModel struct {
	mu    sync.Mutex
	steps []string
	n     int
	seen  []string // the last message of every request
}

func (m *bareModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	m.mu.Lock()
	step := m.steps[min(m.n, len(m.steps)-1)]
	m.n++
	m.seen = append(m.seen, req.Messages[len(req.Messages)-1].Content)
	m.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{
		"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "```javascript\n" + step + "\n```"}, "finish_reason": "stop"}},
		"usage":   map[string]int{"prompt_tokens": 100, "completion_tokens": 10},
	})
}

const fetchOverdue = `const db = require('mcp/data');
function all(fn, args, key) {
  let rows = [], page = 1, r;
  do { r = fn(Object.assign({}, args, { page })); rows = rows.concat(r[key]); page++; } while (page <= r.total_pages);
  return rows;
}
`

func TestCodeBareArms(t *testing.T) {
	d := Generate(1)
	task, _ := TaskByID(Tasks(d), "overdue_de")
	answer := `const de = new Set(X.de);
const mine = X.overdue.filter(i => de.has(i.customer_id));
answer({ invoice_count: mine.length, total_cents: mine.reduce((s, i) => s + i.amount_cents, 0) });`
	keep := func(v string) string {
		return fetchOverdue + v + `.de = all(db.listCustomers, { country: 'DE' }, 'customers').map(c => c.id);
` + v + `.overdue = all(db.listInvoices, { status: 'overdue' }, 'invoices');
log('fetched');`
	}
	cases := map[string]struct {
		steps []string
		shown string // what the second call is shown of what carried
	}{
		"state":  {[]string{keep("state"), strings.ReplaceAll(answer, "X.", "state.")}, "state (shape only)"},
		"data":   {[]string{keep("data"), strings.ReplaceAll(answer, "X.", "data.")}, "data (current value)"},
		"script": {[]string{fetchOverdue + "const X = {};\n" + strings.Replace(keep("X"), fetchOverdue, "", 1) + "\n" + answer}, ""},
	}
	for arm, c := range cases {
		t.Run(arm, func(t *testing.T) {
			m := &bareModel{steps: c.steps}
			srv := httptest.NewServer(m)
			defer srv.Close()
			ep := Endpoint{BaseURL: srv.URL, APIKey: "test", HTTPClient: srv.Client(), MaxTurns: 6}
			r := Plan{Data: d, Tasks: []Task{task}, Agents: []Agent{CodeBare{Endpoint: ep, Arm: arm}}, Models: []string{"m"}, Reps: 1}.Run(context.Background())[0]
			if !r.Correct || r.Error != "" || r.Turns != len(c.steps) || r.ToolCalls == 0 {
				t.Fatalf("%+v", r)
			}
			if c.shown != "" && !strings.HasPrefix(m.seen[1], c.shown) {
				t.Errorf("second call shown %.80q, want %q", m.seen[1], c.shown)
			}
		})
	}
}

// Under script nothing carries: what a first script kept is gone for the
// second, which then fails on it.
func TestCodeBareScriptCarriesNothing(t *testing.T) {
	d := Generate(1)
	task, _ := TaskByID(Tasks(d), "lookup")
	m := &bareModel{steps: []string{"state.c = require('mcp/data').getCustomer({ id: 'C0042' }); log('ok');", "answer({ plan: state.c.plan, country: state.c.country });"}}
	srv := httptest.NewServer(m)
	defer srv.Close()
	ep := Endpoint{BaseURL: srv.URL, APIKey: "test", HTTPClient: srv.Client(), MaxTurns: 3}
	r := Plan{Data: d, Tasks: []Task{task}, Agents: []Agent{CodeBare{Endpoint: ep, Arm: "script"}}, Models: []string{"m"}, Reps: 1}.Run(context.Background())[0]
	if r.Correct {
		t.Fatalf("state carried under script: %+v", r)
	}
	if !strings.Contains(m.seen[2], "Cannot read property") && !strings.Contains(m.seen[2], "undefined") {
		t.Errorf("third call shown %.200q, want the second script's error", m.seen[2])
	}
}
