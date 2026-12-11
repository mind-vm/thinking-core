package agentloop

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/mind-vm/thinking-core/llm"
)

func rs(runID, typ, content string, args any) RunStep {
	raw := json.RawMessage(`{}`)
	if args != nil {
		raw, _ = json.Marshal(args)
	}
	return RunStep{RunID: runID, StepType: typ, Content: content, ToolArgs: raw}
}

func TestSplitRun(t *testing.T) {
	old := []RunStep{rs("r1", "user", "q1", nil), rs("r1", "response", "a1", nil)}
	cur := []RunStep{rs("r2", "user", "q2", nil), rs("r2", "execute_js", "x", nil)}

	t.Run("the run is what shares the last user step's id", func(t *testing.T) {
		prior, run, id, ok := splitRun(append(append([]RunStep{}, old...), cur...))
		if !ok || id != "r2" || len(prior) != 2 || len(run) != 2 {
			t.Fatalf("got ok=%v id=%q prior=%d run=%d", ok, id, len(prior), len(run))
		}
	})
	t.Run("a step of another run inside the span is not part of it", func(t *testing.T) {
		steps := append(append([]RunStep{}, cur...), rs("other", "response", "stray", nil))
		_, run, _, ok := splitRun(steps)
		if !ok || len(run) != 2 {
			t.Fatalf("ok=%v run=%d, want the 2 steps of r2", ok, len(run))
		}
	})
	t.Run("a legacy user step without a RunID is a closed run", func(t *testing.T) {
		legacy := []RunStep{rs("", "user", "q", nil), rs("", "execute_js", "x", nil)}
		prior, run, _, ok := splitRun(legacy)
		if ok || len(run) != 0 || len(prior) != 2 {
			t.Fatalf("ok=%v prior=%d run=%d, want not ok and everything prior", ok, len(prior), len(run))
		}
	})
	t.Run("no user step", func(t *testing.T) {
		_, _, _, ok := splitRun([]RunStep{rs("r", "execute_js", "x", nil)})
		if ok {
			t.Fatal("ok with no user step")
		}
		if hasUserStep([]RunStep{rs("r", "execute_js", "x", nil)}) {
			t.Fatal("hasUserStep true with none")
		}
	})
	t.Run("empty", func(t *testing.T) {
		if _, _, _, ok := splitRun(nil); ok {
			t.Fatal("ok on nothing")
		}
	})
}

func TestViewRun(t *testing.T) {
	turn := func(kind string) RunStep {
		return rs("r", StepTypeCorrection, "c", assistantTurnArgs{Kind: kind, Reply: "r"})
	}
	cases := []struct {
		name string
		run  []RunStep
		want runView
	}{
		{"just started", []RunStep{rs("r", "user", "q", nil)}, runView{}},
		{"iter counts scripts and corrections",
			[]RunStep{rs("r", "user", "q", nil), rs("r", "execute_js", "a", nil), rs("r", "execute_js_result", "o", nil), turn(correctionEmpty), rs("r", "execute_js", "b", nil)},
			runView{iter: 3, emptyRetries: 1}},
		{"prose budget covers both prose kinds",
			[]RunStep{turn(correctionNoScript), turn(correctionStaleCode), turn(correctionEmpty)},
			runView{iter: 3, proseRetries: 2, emptyRetries: 1}},
		{"answer corrections counted from results",
			[]RunStep{rs("r", "execute_js_result", "o", resultArgs{AnswerCorrected: true}), rs("r", "execute_js_result", "o", resultArgs{AnswerCorrected: true}), rs("r", "execute_js_result", "o", nil)},
			runView{answerCorrections: 2}},
		{"lastError is the last result's, cleared by a success",
			[]RunStep{rs("r", "execute_js_result", "e", resultArgs{Error: "boom"}), rs("r", "execute_js_result", "ok", nil)},
			runView{}},
		{"lastError survives corrections between results",
			[]RunStep{rs("r", "execute_js_result", "e", resultArgs{Error: "boom"}), turn(correctionEmpty)},
			runView{iter: 1, emptyRetries: 1, lastError: "boom"}},
		{"closed by response", []RunStep{rs("r", "user", "q", nil), rs("r", "response", "a", nil)}, runView{closed: true}},
		{"closed by error", []RunStep{rs("r", "user", "q", nil), rs("r", "error", "e", nil)}, runView{closed: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := viewRun(tc.run)
			got.pending = nil
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}

	t.Run("pending is a trailing script without a result", func(t *testing.T) {
		run := []RunStep{rs("r", "user", "q", nil), rs("r", "execute_js", "a", nil)}
		if v := viewRun(run); v.pending == nil || v.pending.Content != "a" {
			t.Fatalf("pending = %+v", v.pending)
		}
		run = append(run, rs("r", "execute_js_result", "o", nil))
		if v := viewRun(run); v.pending != nil {
			t.Fatalf("pending = %+v after the result", v.pending)
		}
	})
}

func TestRunHistory(t *testing.T) {
	run := []RunStep{
		rs("r", "user", "q", nil),
		rs("r", StepTypeCorrection, "", assistantTurnArgs{Kind: correctionEmpty}),
		rs("r", StepTypeCorrection, "fix it", assistantTurnArgs{Kind: correctionEmpty, Reply: noTextArrived, ThoughtSignatures: []string{"s1"}}),
		rs("r", "execute_js", "log(1)", assistantTurnArgs{Reply: "thinking\n```javascript\nlog(1)\n```", ThoughtSignatures: []string{"s2"}}),
		rs("r", "execute_js_result", "1", nil),
		rs("r", StepTypeSummary, "summary text", nil),
		rs("r", "execute_js", "legacy()", nil),
	}
	want := []llm.Message{
		{Role: "user", Content: "q"},
		{Role: "assistant", Content: noTextArrived, ThoughtSignatures: []string{"s1"}},
		{Role: "user", Content: "fix it"},
		{Role: "assistant", Content: "thinking\n```javascript\nlog(1)\n```", ThoughtSignatures: []string{"s2"}},
		{Role: "user", Content: executionResultPrefix + "\n1"},
		{Role: "assistant", Content: "```javascript\nlegacy()\n```"},
	}
	if got := runHistory(run); !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v\nwant %#v", got, want)
	}
}

// A correction belongs to its own run. An earlier run replays as it did
// before corrections were stored, or every stored correction would change
// the prompt of the sessions that already existed.
func TestStepToTurnDropsCorrections(t *testing.T) {
	if _, _, ok := stepToTurn(rs("r", StepTypeCorrection, "fix it", assistantTurnArgs{Kind: correctionNoScript, Reply: "x"})); ok {
		t.Fatal("a correction replayed into a later run")
	}
}
