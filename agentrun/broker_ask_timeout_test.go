package agentrun_test

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mind-vm/thinking-core/agentrun"
	"github.com/mind-vm/thinking-core/sandbox"
)

func TestBroker_WithAskTimeoutIsHonoured(t *testing.T) {
	b := agentrun.NewBroker(agentrun.WithAskTimeout(50 * time.Millisecond))
	session := uuid.New()
	end := b.Begin(session, uuid.New(), func(agentrun.Event) {})
	defer end()

	start := time.Now()
	_, err := b.Requester(session).Request(sandbox.InputRequestData{InputType: "confirm", Message: "Proceed?"})
	if err == nil || !strings.Contains(err.Error(), "no reply within 50ms") {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("took %s", time.Since(start))
	}
}

func TestBroker_NonPositiveAskTimeoutKeepsTheDefault(t *testing.T) {
	// A zero timeout would fail the ask at once; the reply must still land.
	for _, d := range []time.Duration{0, -time.Second} {
		b := agentrun.NewBroker(agentrun.WithAskTimeout(d))
		session, org := uuid.New(), uuid.New()
		events := make(chan agentrun.Event, 4)
		end := b.Begin(session, org, func(e agentrun.Event) { events <- e })
		id, errc, valc := asked(t, b, session, events)
		if err := b.Reply(session, org, id, true); err != nil {
			t.Fatal(err)
		}
		if err := <-errc; err != nil || <-valc != true {
			t.Fatalf("d=%s: ask failed: %v", d, err)
		}
		end()
	}
}

// With a person slower than the sandbox's exec timeout, the ask error is the
// broker's, not "execution timeout exceeded".
func TestBroker_AskTimeoutSurfacesAsTheAskErrorNotTheExecTimeout(t *testing.T) {
	b := agentrun.NewBroker(agentrun.WithAskTimeout(150 * time.Millisecond))
	session := uuid.New()
	end := b.Begin(session, uuid.New(), func(agentrun.Event) {})
	defer end()

	sb := sandbox.New(sandbox.InputPack(b.Requester(session)))
	sb.SetExecTimeout(50 * time.Millisecond)
	_, err := sb.Execute(`ask({type: "confirm", message: "ok?"})`)
	if err == nil || !strings.Contains(err.Error(), "no reply within 150ms") {
		t.Fatalf("err = %v, want the ask timeout", err)
	}
}
