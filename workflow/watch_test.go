package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

// putWatched publishes a workflow whose first instances are watched.
func (r *rig) putWatched(id, code string, watchCount int) Definition {
	r.t.Helper()
	d, err := r.eng.PutDefinition(context.Background(), r.tenant.ID,
		Definition{ID: id, Kind: KindWorkflow, Code: code, WatchCount: watchCount})
	if err != nil {
		r.t.Fatal(err)
	}
	return d
}

func (r *rig) definition(id string, version int) Definition {
	r.t.Helper()
	d, err := r.eng.GetDefinition(context.Background(), r.tenant.ID, id, version)
	if err != nil {
		r.t.Fatal(err)
	}
	return d
}

// With a watch of two, the first two instances are watched and the third is
// not, once two have completed: the watch is a count of completions, not of
// starts.
func TestWatched_WatchClosesAtCount(t *testing.T) {
	r := newRig(t, nil)
	r.putWatched("w", `return input;`, 2)
	r.run()

	var ids []string
	for i := 0; i < 2; i++ {
		a := r.startInstance("w", `1`)
		if !a.Watched {
			t.Fatalf("instance %d was not watched while the watch was open", i+1)
		}
		r.waitStatus(a.ID, StatusCompleted, wait)
		ids = append(ids, a.ID)
	}
	d := r.definition("w", 1)
	if d.WatchCompleted != 2 || d.WatchEndedAt == nil {
		t.Fatalf("after 2 completions: completed=%d ended=%v, want 2 and a close time", d.WatchCompleted, d.WatchEndedAt)
	}
	third := r.startInstance("w", `1`)
	if third.Watched {
		t.Fatal("the third instance is watched although the watch of 2 has closed")
	}
	r.waitStatus(third.ID, StatusCompleted, wait)
	if got := r.definition("w", 1).WatchCompleted; got != 2 {
		t.Fatalf("an unwatched completion counted: watch_completed = %d", got)
	}

	// The status events of a watched instance say so and name the version;
	// those of an unwatched one carry neither.
	for _, ev := range r.eventTypes(ids[0], "status") {
		if ev["watched"] != true || ev["definition_version"] != float64(1) {
			t.Fatalf("watched instance status event = %v", ev)
		}
	}
	for _, ev := range r.eventTypes(third.ID, "status") {
		if _, ok := ev["watched"]; ok {
			t.Fatalf("unwatched instance status event = %v", ev)
		}
	}
}

// A failure does not count towards closing the watch: a version that only
// fails is exactly the one that must stay watched.
func TestWatched_FailuresKeepTheWatchOpen(t *testing.T) {
	r := newRig(t, nil)
	r.putWatched("bad", `throw new Error("no");`, 1)
	r.run()
	for i := 0; i < 3; i++ {
		a := r.startInstance("bad", `1`)
		if !a.Watched {
			t.Fatalf("instance %d of a failing version is not watched", i+1)
		}
		r.waitStatus(a.ID, StatusFailed, wait)
	}
	d := r.definition("bad", 1)
	if d.WatchEndedAt != nil || d.WatchCompleted != 0 {
		t.Fatalf("failures moved the watch: completed=%d ended=%v", d.WatchCompleted, d.WatchEndedAt)
	}
}

// A tenant subscribed to `watched` hears each watched instance start, the
// first completion, and every failure, and nothing about unwatched ones.
func TestWatched_WebhookGetsStartedCompletedFailed(t *testing.T) {
	rc := newReceiver(t)
	r := newRig(t, withClient)
	r.subscribe(rc.srv.URL, "watched")
	r.putWatched("ok", `return 1;`, 5)
	r.putWatched("bad", `throw new Error("no");`, 5)
	r.run()
	okA := r.startInstance("ok", `1`)
	r.waitStatus(okA.ID, StatusCompleted, wait)
	badA := r.startInstance("bad", `1`)
	r.waitStatus(badA.ID, StatusFailed, wait)

	type hook struct {
		Type    string
		AgentID string `json:"agent_id"`
		Payload struct {
			Event             string
			DefinitionID      string `json:"definition_id"`
			DefinitionVersion int    `json:"definition_version"`
			Failure           string
		}
	}
	seen := map[string]hook{}
	eventually(t, "started, completed and failed to arrive", wait, func() bool {
		seen = map[string]hook{}
		for _, q := range rc.requests() {
			var h hook
			if err := json.Unmarshal(q.body, &h); err != nil {
				t.Fatal(err)
			}
			if h.Type != "watched" {
				t.Fatalf("receiver got a %q event, subscribed to watched only", h.Type)
			}
			seen[h.AgentID+"/"+h.Payload.Event] = h
		}
		return len(seen) >= 4
	})
	for _, k := range []string{okA.ID + "/started", okA.ID + "/completed", badA.ID + "/started", badA.ID + "/failed"} {
		if _, ok := seen[k]; !ok {
			t.Errorf("no %s webhook; got %v", k, seen)
		}
	}
	if f := seen[badA.ID+"/failed"]; f.Payload.Failure == "" || f.Payload.DefinitionID != "bad" || f.Payload.DefinitionVersion != 1 {
		t.Errorf("failed webhook = %+v, want the failure and the version", f)
	}
}

// Killing a version stops its instances, leaves the others running and
// refuses new starts on it, whatever the definition's kind.
func TestKillVersion_StopsOneVersionAndRetiresIt(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	const sleeper = `sleep(ms("2h")); return 1;`
	r.defineWorkflow("w", sleeper)
	r.defineWorkflow("w", sleeper)
	r.defineWorkflow("other", sleeper)
	r.run()
	v1 := r.startInstanceOf("w", 1)
	v1b := r.startInstanceOf("w", 1)
	v2 := r.startInstanceOf("w", 2)
	other := r.startInstanceOf("other", 1)
	for _, a := range []Agent{v1, v1b, v2, other} {
		r.waitStatus(a.ID, StatusSleeping, wait)
	}

	n, err := r.eng.KillVersion(ctx, r.tenant.ID, "w", 1, false)
	if err != nil || n != 2 {
		t.Fatalf("KillVersion = %d, %v; want 2", n, err)
	}
	for _, a := range []Agent{v1, v1b} {
		if got := r.agent(a.ID).Status; got != StatusKilled {
			t.Errorf("instance of the killed version is %s", got)
		}
	}
	for _, a := range []Agent{v2, other} {
		if got := r.agent(a.ID).Status; got != StatusSleeping {
			t.Errorf("an instance of another version/definition is %s, want sleeping", got)
		}
	}
	_, err = r.eng.Start(ctx, r.tenant.ID, StartSpec{Definition: "w", Version: 1, Input: json.RawMessage(`1`)})
	if !errors.Is(err, ErrState) {
		t.Fatalf("Start on the killed version = %v, want ErrState", err)
	}
	if a, err := r.eng.Start(ctx, r.tenant.ID, StartSpec{Definition: "w", Version: 2, Input: json.RawMessage(`1`)}); err != nil || a.Status != StatusRunning {
		t.Fatalf("Start on the other version = %+v, %v", a, err)
	}
	if n, err := r.eng.KillVersion(ctx, r.tenant.ID, "w", 1, true); err != nil || n != 0 {
		t.Fatalf("second KillVersion = %d, %v; want 0 and no error", n, err)
	}
	if _, err := r.eng.KillVersion(ctx, r.tenant.ID, "w", 9, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("KillVersion of a missing version = %v, want ErrNotFound", err)
	}
	if got := r.definition("w", 1).RetiredAt; got == nil {
		t.Fatal("the killed version has no retired_at")
	}
}

// An agent definition is killed by version too, and a version killed without
// an instance still refuses starts.
func TestKillVersion_AgentDefinition(t *testing.T) {
	r := newRig(t, nil)
	r.define("a", nil, Limits{})
	if n, err := r.eng.KillVersion(context.Background(), r.tenant.ID, "a", 1, false); err != nil || n != 0 {
		t.Fatalf("KillVersion = %d, %v", n, err)
	}
	if _, err := r.eng.Start(context.Background(), r.tenant.ID, StartSpec{Definition: "a", Message: "hi"}); !errors.Is(err, ErrState) {
		t.Fatalf("Start = %v, want ErrState", err)
	}
}

func TestUnwatch_ClosesTheWatchEarly(t *testing.T) {
	r := newRig(t, nil)
	r.putWatched("w", `return 1;`, 20)
	r.run()
	if err := r.eng.Unwatch(context.Background(), r.tenant.ID, "w", 1); err != nil {
		t.Fatal(err)
	}
	if a := r.startInstance("w", `1`); a.Watched {
		t.Fatal("an instance started after Unwatch is watched")
	}
	if err := r.eng.Unwatch(context.Background(), r.tenant.ID, "w", 7); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Unwatch of a missing version = %v, want ErrNotFound", err)
	}
}

func TestPutDefinition_WatchCount(t *testing.T) {
	r := newRig(t, nil)
	if d := r.putWatched("w", `return 1;`, 0); d.WatchCount != DefaultWatchCount {
		t.Fatalf("default watch_count = %d, want %d", d.WatchCount, DefaultWatchCount)
	}
	if got := r.definition("w", 1).WatchCount; got != DefaultWatchCount {
		t.Fatalf("stored watch_count = %d", got)
	}
	_, err := r.eng.PutDefinition(context.Background(), r.tenant.ID, Definition{ID: "x", Kind: KindWorkflow, Code: `return 1;`, WatchCount: -1})
	if !errors.Is(err, ErrInvalidDefinition) {
		t.Fatalf("negative watch_count = %v, want ErrInvalidDefinition", err)
	}
}

func (r *rig) startInstanceOf(def string, version int) Agent {
	r.t.Helper()
	a, err := r.eng.Start(context.Background(), r.tenant.ID, StartSpec{Definition: def, Version: version, Input: json.RawMessage(`1`)})
	if err != nil {
		r.t.Fatal(err)
	}
	return a
}

// The phase span of a watched instance says so, so a trace backend can find
// the first runs of a new version; an unwatched one carries no attribute.
func TestWatched_PhaseSpanCarriesTheAttribute(t *testing.T) {
	tp, sr := newRecorder()
	r := newRig(t, func(o *Options) { o.TracerProvider = tp })
	r.putWatched("w", `return 1;`, 1)
	r.run()
	first := r.startInstance("w", `1`)
	r.waitStatus(first.ID, StatusCompleted, wait)
	second := r.startInstance("w", `1`)
	r.waitStatus(second.ID, StatusCompleted, wait)
	eventually(t, "both runs' phase spans", wait, func() bool { return len(spansNamed(sr, "workflow.phase")) >= 2 })
	got := map[string]string{}
	for _, s := range spansNamed(sr, "workflow.phase") {
		got[attrOf(s, "workflow.agent_id")] = attrOf(s, "workflow.watched")
	}
	if got[first.ID] != "true" || got[second.ID] != "" {
		t.Fatalf("workflow.watched by agent = %v, want true for the first only", got)
	}
}
