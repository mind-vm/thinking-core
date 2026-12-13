package api_test

import (
	"net/http"
	"testing"
)

// A schedule is published with the version, shown back with its next slot, and
// a refused one is a 400 with the reason.
func TestTriggersOverHTTP(t *testing.T) {
	e := newEnv(t, true, 0)
	tok := e.tokenA
	body := func(cron ...map[string]any) map[string]any {
		return map[string]any{"kind": "workflow", "code": "return 1;", "triggers": map[string]any{"cron": cron}}
	}
	if code := e.call(tok, "PUT", "/v1/definitions/nightly", body(map[string]any{"name": "n", "schedule": "30 3 * * *", "tz": "Europe/Berlin", "input": map[string]any{"a": 1}}), nil); code != http.StatusCreated {
		t.Fatalf("PUT = %d", code)
	}
	var out struct {
		Cron []struct {
			Name, Schedule, TZ string
			NextFireAt         string `json:"next_fire_at"`
			SourceVersion      int    `json:"source_version"`
			Runs               []any
		}
	}
	if code := e.call(tok, "GET", "/v1/definitions/nightly/triggers", nil, &out); code != http.StatusOK ||
		len(out.Cron) != 1 || out.Cron[0].Name != "n" || out.Cron[0].TZ != "Europe/Berlin" || out.Cron[0].NextFireAt == "" || out.Cron[0].SourceVersion != 1 || out.Cron[0].Runs == nil {
		t.Fatalf("GET triggers = %d %+v", code, out)
	}
	var def struct {
		Triggers struct{ Cron []map[string]any }
	}
	if code := e.call(tok, "GET", "/v1/definitions/nightly", nil, &def); code != http.StatusOK || len(def.Triggers.Cron) != 1 {
		t.Errorf("the definition does not show its triggers: %d %+v", code, def)
	}
	if code := e.call(tok, "PUT", "/v1/definitions/bad", body(map[string]any{"name": "n", "schedule": "CRON_TZ=UTC @daily"}), nil); code != http.StatusBadRequest {
		t.Errorf("CRON_TZ = %d, want 400", code)
	}
	if code := e.call(tok, "GET", "/v1/definitions/ghost/triggers", nil, nil); code != http.StatusNotFound {
		t.Errorf("unknown definition = %d, want 404", code)
	}
	if code := e.call(e.tokenB, "GET", "/v1/definitions/nightly/triggers", nil, nil); code != http.StatusNotFound {
		t.Errorf("another tenant read the triggers: %d", code)
	}
}
