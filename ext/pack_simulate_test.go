package ext_test

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/ext"
	"github.com/mind-vm/thinking-core/sandbox"
)

func simulated(t *testing.T, st *sandbox.SimState, packs ...sandbox.Pack) *sandbox.Sandbox {
	t.Helper()
	sb := sandbox.New(packs...)
	sb.SetPolicy(sandbox.AllowAll)
	sb.SetGate(sandbox.GateConfig{Simulation: &sandbox.Simulation{State: st}})
	return sb
}

func newState(t *testing.T, seed map[string]any) *sandbox.SimState {
	t.Helper()
	st, err := sandbox.NewSimState(seed)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestSendEmailSimulationRecordsAndSendsNothing(t *testing.T) {
	sent := 0
	st := newState(t, nil)
	sb := simulated(t, st, ext.EmailPack(func(to, subject, body string) error { sent++; return nil }))

	if _, ret, err := sb.ExecuteTurn(`state.ok = sendEmail({to: "a@x.io", subject: "s", body: "b"}); sendEmail({to: "c@x.io", subject: "s2", body: "b2"});`, json.RawMessage(`{}`)); err != nil || !strings.Contains(string(ret), `"ok":true`) {
		t.Fatalf("ret=%s err=%v", ret, err)
	}
	if sent != 0 {
		t.Fatalf("the real backend was called %d times", sent)
	}
	got, _ := st.Get("sendEmail/sent")
	b, _ := json.Marshal(got)
	if want := `[{"body":"b","subject":"s","to":"a@x.io"},{"body":"b2","subject":"s2","to":"c@x.io"}]`; string(b) != want {
		t.Errorf("sent = %s, want %s", b, want)
	}
	// Validate is the real one: a missing recipient is refused before any record.
	if _, _, err := sb.ExecuteTurn(`sendEmail({subject: "x"})`, nil); err == nil || !strings.Contains(err.Error(), "'to' is required") {
		t.Errorf("Validate must run in a simulation, got %v", err)
	}
}

func TestSecretSimulation(t *testing.T) {
	calls := 0
	st := newState(t, map[string]any{"secret/SEEDED": "s3cret-value"})
	sb := simulated(t, st, ext.SecretPack(func(string) (string, error) { calls++; return "real", nil }))

	_, ret, err := sb.ExecuteTurn(`state.a = secret("SEEDED"); state.b = secret("OTHER");`, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]string
	_ = json.Unmarshal(ret, &m)
	if m["a"] != "s3cret-value" || m["b"] != "simulated-secret-OTHER" || calls != 0 {
		t.Errorf("a=%q b=%q backend calls=%d", m["a"], m["b"], calls)
	}
}

// exec has no default simulation, and its Validate must not consult the host:
// a command that does not exist and a cwd that does not exist pass Validate
// and end as a gap, with no process started.
func TestExecSimulationIsAGapAndValidateSkipsTheHost(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	pack := func() sandbox.Pack { return ext.ExecPack(context.Background(), root, ext.ExecOptions{}) }
	script := `exec(["definitely-not-a-command-xyz"], {cwd: "no/such/dir"})`

	// Real: the cwd lookup refuses it in Validate.
	real := sandbox.New(pack())
	real.SetPolicy(sandbox.AllowAll)
	if _, _, err := real.ExecuteTurn(script, nil); err == nil || !strings.Contains(err.Error(), "cwd") {
		t.Fatalf("real: want a cwd refusal, got %v", err)
	}

	sb := simulated(t, newState(t, nil), pack())
	_, _, err = sb.ExecuteTurn(script, nil)
	if err == nil || !strings.Contains(err.Error(), "exec is not available in this run") {
		t.Fatalf("simulated: want the gap, got %v", err)
	}
	// The syntactic checks stay: they do not depend on the machine.
	for script, want := range map[string]string{
		`exec("ls -l")`:                    "pass argv as an array",
		`exec([])`:                         "the command is empty",
		`exec(["x"], {cwd: "/abs"})`:       "is absolute",
		`exec(["x"], {cwd: "../outside"})`: "leaves the project root",
	} {
		if _, _, err := sb.ExecuteTurn(script, nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want %q, got %v", script, want, err)
		}
	}
}

// Packs whose answer is the world's own data are gaps until a scenario
// answers, and the backend behind them is never reached.
func TestNoSimulationPacksAreGapsAndDoNotReachTheBackend(t *testing.T) {
	calls := 0
	mcpPack, err := ext.MCPPack(context.Background(), "gh", countingSession{&calls}, ext.MCPConfig{})
	if err != nil {
		t.Fatal(err)
	}
	sb := simulated(t, newState(t, nil),
		ext.SearchPack(func(string, int) ([]ext.SearchHit, error) { calls++; return nil, nil }),
		ext.StoresPack(countingStores{&calls}),
		mcpPack,
	)
	for _, call := range []string{`documentSearch("q")`, `stores.list()`, `stores.read("id")`, `_mcp_gh.ping({})`, `_mcp_gh.createIssue({})`} {
		if _, _, err := sb.ExecuteTurn(call, nil); err == nil || !strings.Contains(err.Error(), "is not available in this run") {
			t.Errorf("%s: want a gap, got %v", call, err)
		}
	}
	if calls != 0 {
		t.Errorf("a backend was reached %d times", calls)
	}
}

type countingSession struct{ n *int }

func (countingSession) ListTools(context.Context) ([]ext.MCPTool, error) {
	return []ext.MCPTool{{Name: "create_issue"}, {Name: "ping", ReadOnly: true}}, nil
}

func (s countingSession) CallTool(context.Context, string, map[string]any) (ext.MCPResult, error) {
	*s.n++
	return ext.MCPResult{}, nil
}

type countingStores struct{ n *int }

func (s countingStores) List() ([]ext.StoreDoc, error) { *s.n++; return nil, nil }
func (s countingStores) Read(string) (string, error)   { *s.n++; return "", nil }
