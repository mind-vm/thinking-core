package api_test

import (
	"net/http"
	"testing"
)

type originView struct {
	ID        string `json:"id"`
	Origin    string `json:"origin"`
	OriginRef string `json:"origin_ref"`
	StartedBy string `json:"started_by"`
}

// The actor reaches started_by from the authenticated request, a client cannot
// name its own origin, and the list filters by it (i).
func TestOrigin_APIStartFilterAndStream(t *testing.T) {
	e := newEnv(t, false, 0)
	e.define(e.tokenA, "d")

	// There is no JSON field for origin or started_by: a client that sends one is refused.
	if code := e.call(e.tokenA, "POST", "/v1/agents", map[string]any{"definition": "d", "message": "hi", "origin": "cron"}, nil); code != http.StatusBadRequest {
		t.Errorf("POST with origin = %d, want 400", code)
	}
	if code := e.call(e.tokenA, "POST", "/v1/agents", map[string]any{"definition": "d", "message": "hi", "started_by": "mallory"}, nil); code != http.StatusBadRequest {
		t.Errorf("POST with started_by = %d, want 400", code)
	}
	var a originView
	if code := e.call(e.tokenA, "POST", "/v1/agents", map[string]any{"definition": "d", "message": "hi"}, &a, "X-Actor", "alice"); code != http.StatusCreated {
		t.Fatalf("POST = %d", code)
	}
	if a.Origin != "api" || a.StartedBy != "tenant:alice" {
		t.Errorf("created = %+v, want origin api and the actor from X-Actor", a)
	}
	var plain originView
	e.call(e.tokenA, "POST", "/v1/agents", map[string]any{"definition": "d", "message": "hi"}, &plain)
	if plain.StartedBy == "" || plain.StartedBy == a.StartedBy {
		t.Errorf("without X-Actor started_by = %q", plain.StartedBy)
	}

	// An old row.
	var old originView
	e.call(e.tokenA, "POST", "/v1/agents", map[string]any{"definition": "d", "message": "old"}, &old)
	if _, err := e.pool.Exec(t.Context(), `UPDATE agents SET origin = NULL, origin_ref = NULL, started_by = NULL WHERE id = $1`, old.ID); err != nil {
		t.Fatal(err)
	}
	var got originView
	e.call(e.tokenA, "GET", "/v1/agents/"+old.ID, nil, &got)
	if got.Origin != "" {
		t.Errorf("old row origin = %q, want omitted", got.Origin)
	}

	list := func(q string) (int, []originView) {
		var out struct {
			Agents []originView `json:"agents"`
		}
		code := e.call(e.tokenA, "GET", "/v1/agents"+q, nil, &out)
		return code, out.Agents
	}
	for q, want := range map[string]int{"?origin=api": 2, "?origin=unknown": 1, "?origin=cron": 0, "?origin=mcp": 0, "?origin=webhook": 0, "?origin=child": 0, "?origin=api&status=running": 2, "": 3} {
		if code, l := list(q); code != 200 || len(l) != want {
			t.Errorf("GET /v1/agents%s = %d with %d agents, want %d", q, code, len(l), want)
		}
	}
	if code, _ := list("?origin=junk"); code != http.StatusBadRequest {
		t.Errorf("junk origin = %d, want 400", code)
	}
	// The parent path filters in memory.
	if code, l := list("?parent=" + a.ID + "&origin=child"); code != 200 || len(l) != 0 {
		t.Errorf("parent+origin = %d %v", code, l)
	}
	if code, _ := list("?parent=" + a.ID + "&origin=junk"); code != http.StatusBadRequest {
		t.Errorf("parent+junk = %d, want 400", code)
	}

	// (g) /stream carries the started event.
	s := e.open(e.tokenA, a.ID, "")
	seen := s.until(t, "the started event", isEvent("started"))
	if f := seen[len(seen)-1]; f.Data.Args["origin"] != "api" {
		t.Errorf("started frame = %+v", f)
	}
}
