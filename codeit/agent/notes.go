package agent

import (
	"errors"

	"github.com/mind-vm/thinking-core/codeit/config"
	"github.com/mind-vm/thinking-core/sandbox"
)

// takesNotes gives the model a reason to write down what it intends. The
// reason is what works: offered note() by its signature alone, glm-5.3-flash
// called it at 0 of 18 points, told when to use it at 4, with this text at 11.
// Two longer tasks were solved 4 times of 4 with it and once of 4 without
// (docs/bench/08-notes.md).
const takesNotes = "You are an experienced %s developer who keeps notes. Start each script with note(...): what the last result showed, what you intend now, and what you expect to see. " +
	"Later you compare what happened with what you intended, and you notice when you are no longer getting closer.\n\n"

// keepsNotes: on the text channel the loop leaves the bodies of earlier
// scripts out of the prompt, and a note with them. A promise that it can be
// read again would be false there.
//
// Not in Python: a call is a whole script to the model, and at 8 of 18 points
// it wrote a note and nothing else. Asked for comments in its place it wrote
// hardly any, even with an example, so the prompt does not ask
// (docs/bench/08-notes.md).
func keepsNotes(m config.Model) bool { return m.Channel == "tool" }

// notesPack is a function that does nothing. The note is in the script, and
// the script stays in the conversation, while the model's own reasoning is
// not sent back to it.
func notesPack() sandbox.Pack {
	return sandbox.Pack{
		Name: "notes",
		Prompt: "/** Writes down what you now know, what is still missing, and what you do next. It does nothing else; you see it again in every later turn. */\n" +
			"declare function note(text: string): void;",
		Funcs: []sandbox.FuncSpec{{
			Name:  "note",
			Class: sandbox.Compute,
			Validate: func(c sandbox.Call) error {
				if c.String(0) == "" {
					return errors.New("note: text is required")
				}
				return nil
			},
			Handler: func(sandbox.Call) (any, error) { return nil, nil },
		}},
	}
}
