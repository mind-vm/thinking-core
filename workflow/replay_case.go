package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// ReplayCase writes one run of a replay as a scenario file: the instance's own
// record turned into the answers of a case, and what it did into the
// expectations, so a regression found by a replay can become a test that
// needs no database. It reads the source live, as the job does, and passes
// every value through the Redactor before it leaves: the stored report is
// redacted, but the answers here come from the raw record.
//
// Only a principal who may read the replay may export it; the file holds the
// same class of data as the report, plus the answers themselves.
func (e *Engine) ReplayCase(ctx context.Context, tenantID string, actor Actor, id string, run int) ([]byte, error) {
	if err := requireReplay(actor); err != nil {
		return nil, err
	}
	if err := notFoundIfNotUUID(tenantID, id); err != nil {
		return nil, err
	}
	rec, err := scanReplay(e.pool.QueryRow(ctx,
		`SELECT `+replayCols+` FROM simulations s WHERE s.id = $1 AND s.tenant_id = $2 AND s.kind = 'replay'`, id, tenantID))
	if err != nil {
		return nil, err
	}
	var defJSON string
	var srcJSON *string
	if err := e.pool.QueryRow(ctx, `SELECT definition::text, sources::text FROM simulations WHERE id = $1`, id).Scan(&defJSON, &srcJSON); err != nil {
		return nil, err
	}
	var sources []replaySource
	if srcJSON != nil {
		if err := json.Unmarshal([]byte(*srcJSON), &sources); err != nil {
			return nil, fmt.Errorf("workflow: stored sources of replay %s: %w", id, err)
		}
	}
	if run < 1 || run > len(sources) {
		return nil, ErrNotFound
	}
	src := sources[run-1]
	doc, agents, err := readSnapshot(defJSON)
	if err != nil {
		return nil, fmt.Errorf("workflow: stored definition of replay %s: %w", id, err)
	}
	in, why, err := e.readReplayInputs(ctx, e.pool, tenantID, src, doc.definition(), agents)
	if err != nil {
		return nil, err
	}
	if why != "" {
		return nil, invalidf("replay %s run %d: %s", id, run, why)
	}

	version := rec.Definition.Version
	if rec.Definition.Draft || version == 0 {
		version = src.Version
	}
	c := scenario.Case{
		Instance:   src.InstanceID,
		Replay:     id,
		ExportedAt: time.Now(),
		Workflow:   fmt.Sprintf("%s@%d", rec.Definition.ID, version),
		Draft:      rec.Definition.Draft,
		Origin:     in.start.Origin,
		Start:      src.CreatedAt,
		Approvals:  map[string]scenario.ApprovalAnswers{},
		Children:   map[string][]scenario.Answer{},
	}
	r := e.opts.Redactor
	redact := func(raw []byte) (json.RawMessage, error) { return redactJSONValues(r, raw) }
	if c.Input, err = redact(in.start.Input); err != nil {
		return nil, invalidf("replay %s run %d: the input cannot be written redacted: %v", id, run, err)
	}

	idx := make([]int, 0, len(in.record.Calls))
	for i := range in.record.Calls {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	for _, i := range idx {
		call := in.record.Calls[i]
		if engineOwned(call.Name) {
			continue
		}
		cc := scenario.CaseCall{Name: call.Name, Err: r.Apply(call.Err), Marked: call.ArgsHash == ""}
		if !cc.Marked && len(call.Result) > 0 {
			if cc.Result, err = redact(call.Result); err != nil {
				return nil, invalidf("replay %s run %d: the result of call #%d cannot be written redacted: %v", id, run, i, err)
			}
		}
		c.Calls = append(c.Calls, cc)
	}
	// Calls the events say ran but the record holds no row for: a Sensitive
	// call that is not a Write or Irreversible one leaves none.
	for _, i := range slices.Sorted(mapKeys(in.record.Old)) {
		old := in.record.Old[i]
		if _, ok := in.record.Calls[i]; ok || engineOwned(old.name) {
			continue
		}
		switch old.verdict {
		case "allow", "approved", "granted":
			if !slices.Contains(c.Unrecorded, old.name) {
				c.Unrecorded = append(c.Unrecorded, old.name)
			}
		}
	}

	for _, g := range in.signals {
		if g.Payload, err = redact(g.Payload); err != nil {
			return nil, invalidf("replay %s run %d: a signal cannot be written redacted: %v", id, run, err)
		}
		c.Signals = append(c.Signals, scenario.SignalAnswer{Name: g.Name, Payload: g.Payload, At: fmt.Sprintf("%dms", g.AtMs)})
	}
	for fn, list := range in.approvals {
		out := scenario.ApprovalAnswers{}
		for _, a := range list.Each {
			a.Reason = r.Apply(a.Reason)
			for name, v := range a.Edits {
				if a.Edits[name], err = redact(v); err != nil {
					return nil, invalidf("replay %s run %d: a changed field cannot be written redacted: %v", id, run, err)
				}
			}
			out.Each = append(out.Each, a)
		}
		c.Approvals[r.Apply(fn)] = out
	}
	for _, a := range in.ask {
		if a.Answer, err = redact(a.Answer); err != nil {
			return nil, invalidf("replay %s run %d: an answer cannot be written redacted: %v", id, run, err)
		}
		c.Ask = append(c.Ask, a)
	}
	for name, list := range in.children {
		out := make([]scenario.Answer, len(list))
		for i, a := range list {
			if a.Returns != nil {
				if a.Returns, err = redact(a.Returns); err != nil {
					return nil, invalidf("replay %s run %d: an agent's output cannot be written redacted: %v", id, run, err)
				}
			}
			if a.Error != nil {
				s := r.Apply(*a.Error)
				a.Error = &s
			}
			out[i] = a
		}
		c.Children[name] = out
	}
	// The real side was stored redacted when the replay was queued; it is what
	// production did, and so what the case expects.
	if src.Real == nil {
		return nil, invalidf("replay %s run %d has no record of what the instance did", id, run)
	}
	c.Real = *src.Real
	b, err := scenario.MarshalCase(c)
	if err != nil {
		return nil, invalidf("replay %s run %d: %v", id, run, err)
	}
	return b, nil
}

func mapKeys[K comparable, V any](m map[K]V) func(func(K) bool) {
	return func(yield func(K) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}
