package ext

import (
	"fmt"
	"math"

	"github.com/dop251/goja"

	"github.com/mind-vm/thinking-core/sandbox"
)

// requireText refuses an argument that is not a string. JavaScript turns
// anything into text, so a slip in the script (a forgotten return is undefined,
// an array joins itself with commas) used to become the file's content while
// the call reported success, and the agent went on believing in a file it had
// destroyed. Refusing it costs one turn.
//
// The slip seen in recorded runs is a template literal holding code that has
// backticks of its own: `…MustCompile(`-+`)…` parses, as one text minus another,
// and is NaN. So NaN gets that advice instead of the general one.
//
// A replayed call is let through: it ran before, and refusing it now would
// not take the write back, only change what the script sees.
func requireText(c sandbox.Call, i int, what, advice string) error {
	if _, ok := c.Arg(i).(string); ok || c.Replayed() {
		return nil
	}
	if f, ok := c.Arg(i).(float64); ok && math.IsNaN(f) {
		advice = nanAdvice
	}
	return fmt.Errorf("%s: %s must be a string, but it is %s. The file was not changed. %s", c.Name, what, describeValue(c.Value(i)), advice)
}

// describeValue names a value the way the script's author would look for it:
// NaN and undefined are the traces of different mistakes. An object's content
// stays out, since it can be long and says less than its kind.
func describeValue(v goja.Value) string {
	if v == nil || goja.IsUndefined(v) {
		return "undefined"
	}
	if goja.IsNull(v) {
		return "null"
	}
	if obj, ok := v.(*goja.Object); ok {
		switch kind := obj.ClassName(); kind {
		case "Array":
			return "an array"
		case "Function":
			return "a function"
		case "RegExp":
			return "a regular expression"
		default:
			return "an object"
		}
	}
	switch x := v.Export().(type) {
	case float64:
		if math.IsNaN(x) {
			return "NaN"
		}
		return "the number " + v.String()
	case int64:
		return "the number " + v.String()
	case bool:
		return "the boolean " + v.String()
	}
	return "not text"
}

const (
	contentAdvice = `Pass the text itself: lines.join("\n") for an array of lines, JSON.stringify(value, null, 2) for data.`
	findAdvice    = "Pass the exact text as it stands in the file; patterns are not supported."
	nanAdvice     = "A backtick inside a template literal ends it, and an operator after it then calculates with the pieces: write each inner backtick as \\`, or put the text between <<<END and a line that is only END."
	replaceAdvice = `Pass the new text itself, or "" to delete the text that was found.`
)
