package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"slices"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/pgstore"
)

// replayRecord is what an ended workflow instance's program run left behind:
// the script's identity, the clock and seed it ran under, and every call it
// had answered. A replay answers a new version from it.
type replayRecord struct {
	// Seq is the program step's seq, the script_seq its calls are keyed by.
	Seq int64
	// Seed and ClockMs are what Math.random and Date.now were pinned to. Seed 0
	// is never returned: it is replaced by the value production would derive,
	// from the real instance's id, because the simulation's own session id
	// differs and would draw another sequence.
	Seed    uint64
	ClockMs int64
	// Calls includes forgotten records: an ended script's are all forgotten.
	Calls map[int]sandbox.CallRecord
	// Old is what the engine's events say each call ended as, which names the
	// calls the record has no row for (refused ones).
	Old         map[int]oldCall
	Fingerprint string
}

// readReplayRecord reads the record of instanceID's one program run. A non-empty
// why is a refusal that says what to do instead; the error is for a read that
// failed.
func readReplayRecord(ctx context.Context, q pgstore.Querier, instanceID string) (rec replayRecord, why string, err error) {
	store := pgstore.New(nil).On(q)
	steps, err := store.StepsAfter(ctx, instanceID, 0, 0)
	if err != nil {
		return rec, "", err
	}
	var prog []agentloop.RunStep
	for _, s := range steps {
		if s.StepType != "execute_js" {
			continue
		}
		var a struct{ Kind string }
		if json.Unmarshal(s.ToolArgs, &a) == nil && a.Kind == "program" {
			prog = append(prog, s)
		}
	}
	switch len(prog) {
	case 0:
		return rec, "the instance ran no program script, so there is no record to replay", nil
	case 1:
	default:
		return rec, "replay is per run; this instance continued as new, so replay the run you mean from its own instance", nil
	}
	step := prog[0]
	var args struct {
		ClockMs int64  `json:"clock_ms"`
		Seed    uint64 `json:"seed"`
	}
	_ = json.Unmarshal(step.ToolArgs, &args)
	// The same fallback as agentloop's replayDeterminism, for a step written
	// before the clock and seed were stored: it is what the instance actually
	// saw when it was run again from its stored step.
	if args.ClockMs == 0 {
		args.ClockMs = step.CreatedAt.UnixMilli()
	}
	if args.Seed == 0 {
		h := fnv.New64a()
		// The stored session id, not the caller's spelling: the uuid column
		// finds an uppercase id too, and production hashed its own
		// lowercase one.
		fmt.Fprintf(h, "%s\x00%d", step.SessionID, step.Seq)
		args.Seed = h.Sum64()
	}
	rec.Seq, rec.Seed, rec.ClockMs = step.Seq, args.Seed, args.ClockMs
	if rec.Calls, err = store.Calls().RecordOf(ctx, step.SessionID, step.Seq); err != nil {
		return rec, "", err
	}
	if rec.Old, err = oldCallAccounts(ctx, q, step.SessionID, step.Seq); err != nil {
		return rec, "", err
	}
	rec.Fingerprint = fingerprintOf(rec.Calls)
	return rec, "", nil
}

// fingerprintOf is what a queued replay checks again when it runs: a record
// that changed in between was not the one the person asked about. It covers
// each call's identity and outcome, not the result itself, which can be large.
func fingerprintOf(calls map[int]sandbox.CallRecord) string {
	idx := make([]int, 0, len(calls))
	for i := range calls {
		idx = append(idx, i)
	}
	slices.Sort(idx)
	h := sha256.New()
	for _, i := range idx {
		c := calls[i]
		fmt.Fprintf(h, "%d\x00%s\x00%s\x00%s\x00%d\n", i, c.Name, c.ArgsHash, c.Err, len(c.Result))
	}
	return hex.EncodeToString(h.Sum(nil))
}
