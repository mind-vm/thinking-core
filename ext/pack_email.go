package ext

import (
	"fmt"
	"strings"

	"github.com/mind-vm/thinking-core/sandbox"
)

// EmailPack exposes a synchronous `sendEmail({to, subject, body})`
// primitive. It takes a send callback rather than a concrete mailer so
// this package stays transport-agnostic — the application's Capability
// closes the callback over its configured sender + from address.
//
// Every call is an Irreversible call named "sendEmail", with the recipient as
// its target; sandbox.DefaultPolicy asks about it unless granted via
// DefaultPolicy.AllowTools.
//
// The argument is an object so the call site is self-documenting and
// resilient to added optional fields. Returns true on success; a send
// error surfaces as a catchable JS throw.
func EmailPack(send func(to, subject, body string) error) sandbox.Pack {
	return sandbox.Pack{
		Name:        "sendEmail",
		Description: "Send a plain-text email — sendEmail({to, subject, body})",
		Prompt: `// --- Email ---
/** Send a plain-text email. Returns true on success; throws on failure. */
declare function sendEmail(msg: { to: string; subject: string; body: string }): boolean;`,
		HelpEntries: map[string]string{
			"sendEmail": `sendEmail({to, subject, body}) — Send a plain-text email. Returns true; throws on failure.
  Example: sendEmail({ to: "ops@example.com", subject: "Run done", body: "Finished." });`,
		},
		Funcs: []sandbox.FuncSpec{{
			Name:  "sendEmail",
			Class: sandbox.Irreversible,
			Targets: func(args []any) []string {
				if m, ok := argAt(args, 0).(map[string]any); ok {
					if to := strings.TrimSpace(asString(m["to"])); to != "" {
						return []string{to}
					}
				}
				return nil
			},
			Validate: func(c sandbox.Call) error {
				if c.Arg(0) == nil {
					return fmt.Errorf("sendEmail: an argument object {to, subject, body} is required")
				}
				obj := c.Map(0)
				if obj == nil {
					return fmt.Errorf("sendEmail: argument must be an object {to, subject, body}")
				}
				if strings.TrimSpace(asString(obj["to"])) == "" {
					return fmt.Errorf("sendEmail: 'to' is required")
				}
				return nil
			},
			Ask: func(c sandbox.Call) string {
				return fmt.Sprintf("Allow the agent to send an email to %s (subject: %s)?", asString(c.Map(0)["to"]), asString(c.Map(0)["subject"]))
			},
			Handler: func(c sandbox.Call) (any, error) {
				obj := c.Map(0)
				if send == nil {
					return nil, fmt.Errorf("sendEmail: no email backend configured")
				}
				if err := send(asString(obj["to"]), asString(obj["subject"]), asString(obj["body"])); err != nil {
					return nil, fmt.Errorf("sendEmail: %w", err)
				}
				return true, nil
			},
		}},
	}
}

func asString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}
