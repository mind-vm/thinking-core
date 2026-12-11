package cli

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
)

// cliResolver answers a suspension by asking the person at the terminal, so
// the CLI waits in the call the way it always has while the loop underneath
// takes the suspend path that an engine host uses across days.
//
// The three answers are kept apart on purpose:
//   - Approval goes through the prompter itself, where --approve auto and
//     deny answer "may I?" for the user. That keeps those flags meaning what
//     they did before approvals suspended.
//   - Input goes through questions(), which refuses to answer in auto and
//     deny: a script's question has no answer the flag could give on the
//     user's behalf (see terminalPrompter.questions).
//   - Sleep is delegated to the loop's own wait. The CLI does not register
//     SleepPack, so none normally arrives, but a host-registered pack or a
//     future one must not hang the run.
func cliResolver(p *terminalPrompter) agentloop.Resolver {
	asker := p.questions()
	return func(ctx context.Context, s sandbox.Suspension) (agentloop.Resume, error) {
		if err := ctx.Err(); err != nil {
			return agentloop.Resume{}, context.Cause(ctx)
		}
		switch s.Reason {
		case sandbox.SuspendApproval:
			var pl sandbox.ApprovalPayload
			if err := json.Unmarshal(s.Payload, &pl); err != nil {
				return agentloop.Resume{}, fmt.Errorf("approval payload: %w", err)
			}
			v, err := p.Request(sandbox.InputRequestData{InputType: "confirm", Message: pl.Question})
			if err != nil {
				// An approval that could not be asked used to surface in the
				// script as the prompt's error; a denial carrying it keeps
				// that catchable instead of ending the whole run.
				return agentloop.Resume{Call: s.Call, Kind: agentloop.ResumeDenied, Reason: err.Error()}, nil
			}
			if yes, _ := v.(bool); yes {
				return agentloop.Resume{Call: s.Call, Kind: agentloop.ResumeGranted}, nil
			}
			return agentloop.Resume{Call: s.Call, Kind: agentloop.ResumeDenied}, nil
		case sandbox.SuspendInput:
			var req sandbox.InputRequestData
			if err := json.Unmarshal(s.Payload, &req); err != nil {
				return agentloop.Resume{}, fmt.Errorf("input payload: %w", err)
			}
			v, err := asker.Request(req)
			if err != nil {
				return agentloop.Resume{}, err
			}
			raw, err := json.Marshal(v)
			if err != nil {
				return agentloop.Resume{}, fmt.Errorf("answer: %w", err)
			}
			return agentloop.Resume{Call: s.Call, Kind: agentloop.ResumeAnswered, Value: raw}, nil
		}
		return agentloop.ResolveSleep(ctx, s)
	}
}
