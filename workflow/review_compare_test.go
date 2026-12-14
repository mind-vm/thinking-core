package workflow

import (
	"encoding/json"
	"errors"
	"testing"
)

// A definition read back from the database carries an empty pricing object
// where the draft carries none; the Vorlage must not call that a change.
func TestCompareDefinitions_EmptyPricingIsNotAChange(t *testing.T) {
	for _, tc := range []struct{ name, was, now string }{
		{"absent and empty object", ``, `{}`},
		{"null and empty object", `null`, `{}`},
		{"spacing", `{"a": 1}`, `{"a":1}`},
	} {
		base := Definition{Pricing: json.RawMessage(tc.was)}
		fields, _ := compareDefinitions(&base, Definition{Pricing: json.RawMessage(tc.now)}, nil)
		for _, f := range fields {
			t.Errorf("%s: spurious change %+v", tc.name, f)
		}
	}
	base := Definition{Pricing: json.RawMessage(`{}`)}
	fields, _ := compareDefinitions(&base, Definition{Pricing: json.RawMessage(`{"input_micros_per_mtok":3}`)}, nil)
	if len(fields) != 1 || fields[0].Field != "pricing" {
		t.Errorf("a real pricing change shows as %+v", fields)
	}
}

func TestCheckRoleCombination_RefusesAuthorWithReplay(t *testing.T) {
	if err := checkRoleCombination([]string{AuthorRole, ReplayRole}); !errors.Is(err, ErrInvalid) {
		t.Errorf("author+replay: %v, want ErrInvalid", err)
	}
	if err := checkRoleCombination([]string{ReplayRole, "simulator"}); err != nil {
		t.Errorf("replay alone refused: %v", err)
	}
}
