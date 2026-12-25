package ext

import (
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/mind-vm/goja"

	"github.com/mind-vm/thinking-core/sandbox"
)

// FileText is the text writeFile puts into a file for its second argument. It
// is exported for a host that shows a write before it happens: the arguments
// it is given are the script's, and only this says what they become.
//
// The pack declares a list of lines and nothing else. Source code is full of
// backticks and \n, which break inside one long template literal; line by line,
// a model picks quotes that fit, and an \n that became a line break is seen
// here instead of in the file (docs/bench/09-writing-code-from-javascript.md).
//
// One string is taken as it stands, though no declaration says so: a script
// that reads a file, changes the text and writes it back has a string, and
// splitting it would be one more thing to get wrong.
//
// The file ends with a line break, as text files do, unless it is empty. An
// entry may end in \r, which is what splitting a file with Windows line ends
// leaves.
func FileText(v any) (string, error) {
	switch v := v.(type) {
	case string:
		return v, nil
	case []any:
		lines := make([]string, len(v))
		for i, x := range v {
			line, ok := x.(string)
			if !ok {
				return "", fmt.Errorf("lines[%d] is not a string", i)
			}
			if strings.ContainsAny(strings.TrimSuffix(line, "\r"), "\r\n") {
				return "", fmt.Errorf("lines[%d] holds a line break, and one entry is one line. %s", i, lineBreakAdvice)
			}
			lines[i] = line
		}
		text := strings.Join(lines, "\n")
		if text != "" && !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		return text, nil
	}
	return "", errors.New("the content is neither a list of lines nor a string")
}

// requireFileText is requireText for what writeFile takes.
func requireFileText(c sandbox.Call, i int) error {
	list, ok := c.Arg(i).([]any)
	if !ok {
		return requireText(c, i, "the content", contentAdvice)
	}
	if c.Replayed() {
		return nil
	}
	if _, err := FileText(list); err != nil {
		return fmt.Errorf("%s: the file was not changed: %w", c.Name, err)
	}
	return nil
}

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
	contentAdvice = "Pass the file's lines as an array of strings; for data, JSON.stringify(value, null, 2)."
	findAdvice    = `Pass the exact text as it stands in the file, as one string: lines.join("\n") for several lines. Patterns are not supported.`
	nanAdvice     = "A backtick inside a template literal ends it, and an operator after it then calculates with the pieces: write each inner backtick as \\`."
	replaceAdvice = `Pass the new text itself as one string, lines.join("\n") for several lines, or "" to delete the text that was found.`
	// The usual cause is source code that needs the two characters.
	lineBreakAdvice = `Where source code needs the two characters \n, write \\n; otherwise make it two entries. Text you already have as one string goes in as it is, without the array.`
)
