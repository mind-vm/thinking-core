package diagram

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// eolOf is the line ending the file already uses; a file with none gets "\n".
// A new line in another style would show up as a change on every editor and
// diff that shows whitespace.
func eolOf(code string) string {
	i := strings.IndexAny(code, "\r\n")
	switch {
	case i < 0:
		return "\n"
	case code[i] == '\r' && i+1 < len(code) && code[i+1] == '\n':
		return "\r\n"
	case code[i] == '\r':
		return "\r"
	}
	return "\n"
}

func lineStart(code string, at int) int {
	return strings.LastIndexAny(code[:at], "\r\n") + 1
}

func lineEnd(code string, at int) int {
	if i := strings.IndexAny(code[at:], "\r\n"); i >= 0 {
		return at + i
	}
	return len(code)
}

func leadingSpace(s string) string {
	return s[:len(s)-len(strings.TrimLeft(s, " \t"))]
}

// insertionPoint is where the two lines go and how they are wrapped. On their
// own lines with the anchor's indentation whenever the anchor has its line to
// itself; on the anchor's line, when it does not, because a new line there
// would cut a statement the author put on one.
func insertionPoint(code string, ins *insertSite, position string) (at int, wrap func(l1, l2 string) string) {
	eol := eolOf(code)
	ls := lineStart(code, ins.start)
	indent := leadingSpace(code[ls:ins.start])
	if position == positionBefore {
		if strings.TrimLeft(code[ls:ins.start], " \t") == "" {
			return ls, func(l1, l2 string) string { return indent + l1 + eol + indent + l2 + eol }
		}
		return ins.start, func(l1, l2 string) string { return l1 + " " + l2 + " " }
	}
	e := ins.afterEnd
	le := lineEnd(code, e)
	if strings.TrimSpace(code[e:le]) == "" {
		return le, func(l1, l2 string) string { return eol + indent + l1 + eol + indent + l2 }
	}
	// Code or a comment follows on the line. The parser ends a statement
	// before its ";" and an ASI-terminated one has none, so a statement that
	// does not end in one gets it, or the new const would read as part of it.
	semi := ""
	if code[e-1] != ';' {
		semi = ";"
	}
	return e, func(l1, l2 string) string { return semi + " " + l1 + " " + l2 }
}

func identPart(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '$' }

// approvalVar names the variable the new approval's answer is kept in. It
// avoids every name the script binds or reads anywhere, not only the ones in
// scope at the insertion: a clash would silently read another variable.
func approvalVar(g *Graph, role string) string {
	var sb strings.Builder
	for _, r := range role {
		if identPart(r) {
			sb.WriteRune(r)
		} else {
			sb.WriteByte('_')
		}
	}
	base := "freigabe_" + sb.String()
	taken := func(name string) bool {
		_, bound := g.scan.bound[name]
		_, used := g.scan.uses[name]
		_, top := g.scan.tops[name]
		return bound || used || top
	}
	name := base
	for n := 2; taken(name); n++ {
		name = fmt.Sprintf("%s_%d", base, n)
	}
	return name
}

// dataInScope says whether the data of another approval means the same thing
// when written at offset at: each name it holds must be a single top-level
// const declared before that point, or a global the script never rebinds.
func dataInScope(g *Graph, from *insertSite, at int) string {
	if from.dataBad {
		return "a function or this"
	}
	for _, name := range from.dataFree {
		d := g.scan.tops[name]
		switch {
		case d != nil && d.kind == "const" && d.count == 1 && g.scan.bound[name] == 1 && g.scan.declEnd[name] <= at:
		case d == nil && g.scan.bound[name] == 0 && nonPackGlobals[name]:
		default:
			return name
		}
	}
	return ""
}

// onRejectText is the value the new approval returns when nobody approves, as
// source: the caller's JSON, or the literal another approval already returns.
func onRejectText(i int, e Edit, from *insertSite) (string, error) {
	if len(bytes.TrimSpace(e.OnReject)) == 0 {
		if from != nil && from.rejectText != "" {
			return from.rejectText, nil
		}
		return "", refusal(i, e.Node, CodeOnRejectRequired,
			"add_approval needs on_reject, the value the workflow returns when nobody approves, for example {\"status\":\"abgelehnt\"}. It is copied only from a data_from approval that returns a plain literal.")
	}
	if len(e.OnReject) > maxOnRejectBytes {
		return "", refusal(i, e.Node, CodeBadOnReject, "on_reject is longer than %d bytes; pass a smaller value", maxOnRejectBytes)
	}
	var probe bytes.Buffer
	if err := json.Compact(&probe, e.OnReject); err != nil {
		return "", refusal(i, e.Node, CodeBadOnReject, "on_reject is not valid JSON (%v); pass the value to return, for example {\"status\":\"abgelehnt\"}", err)
	}
	if !utf8.Valid(e.OnReject) {
		return "", refusal(i, e.Node, CodeBadOnReject, "on_reject is not valid UTF-8 text")
	}
	// Written out again from the decoded value, not copied: a key spelled
	// with an escape is still the key it decodes to, and in a script
	// `{"__proto__": x}` sets the prototype where JSON has a plain key.
	dec := json.NewDecoder(bytes.NewReader(e.OnReject))
	dec.UseNumber()
	var sb strings.Builder
	if err := emitJSON(dec, &sb); err != nil {
		if errors.Is(err, errProto) {
			return "", refusal(i, e.Node, CodeBadOnReject, "on_reject holds the key __proto__, which a script reads differently from JSON; rename the key")
		}
		return "", refusal(i, e.Node, CodeBadOnReject, "on_reject could not be read (%v); pass the value to return, for example {\"status\":\"abgelehnt\"}", err)
	}
	text := sb.String()
	return text, nil
}

func buildApproval(code string, g *Graph, n *Node, ins *insertSite, e Edit, i int, lim EditLimits) (*planned, error) {
	var warns []string
	data := "null"
	var from *insertSite
	if e.DataFrom != "" {
		src := nodeByID(g, e.DataFrom)
		var ss *editSite
		if src != nil {
			ss = g.sites[e.DataFrom]
		}
		if src == nil || src.Type != kindApproval || ss == nil || ss.ins == nil || !ss.ins.hasData {
			return nil, refusal(i, e.Node, CodeBadDataFrom, "data_from %q is not an approval of the diagram that passes data; name one that does, or leave data_from out", e.DataFrom)
		}
		from = ss.ins
		data = from.dataText
	} else {
		warns = append(warns, "the new approval passes no data, so the approver sees none; pass data_from to show the data of an existing approval")
	}
	at, wrap := insertionPoint(code, ins, e.Position)
	if from != nil {
		if bad := dataInScope(g, from, at); bad != "" {
			return nil, refusal(i, e.Node, CodeDataScope,
				"the data of %q uses %s, which does not mean the same at the place the new approval goes (it is declared later, in a nested place, or more than once). Leave data_from out, or pick an approval whose data only uses constants declared above.",
				e.DataFrom, bad)
		}
	}
	reject, err := onRejectText(i, e, from)
	if err != nil {
		return nil, err
	}
	name := approvalVar(g, e.Role)
	l1 := fmt.Sprintf("const %s = approve(%s, %s, { ttl: ms(%s) });", name, quoteJS('"', e.Role), data, quoteJS('"', e.TTL))
	l2 := fmt.Sprintf("if (when(%s, !%s)) return %s;", quoteJS('"', labelRejected(e.Role)), name, reject)
	return &planned{
		splices: []splicePart{{at, at, wrap(l1, l2)}},
		step:    Step{Op: OpAddApproval, Node: e.Node, Label: approvalStepLabel(e.Position, e.Role, anchorName(n))},
		warn:    func(string) []string { return warns },
		added:   map[string]int{kindApproval: 1, kindEnd: 1},
		role:    e.Role, ttl: e.TTL, anchor: n.ID, position: e.Position,
	}, nil
}

var errProto = errors.New("__proto__")

// emitJSON copies one JSON value from the decoder as source text, in the
// caller's key order. json's string encoder writes U+2028 and U+2029 as
// escapes, which a script needs to keep a string on one line.
func emitJSON(dec *json.Decoder, sb *strings.Builder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch t := tok.(type) {
	case json.Delim:
		if t == '{' {
			sb.WriteByte('{')
			for first := true; dec.More(); first = false {
				kt, err := dec.Token()
				if err != nil {
					return err
				}
				key, _ := kt.(string)
				if key == "__proto__" {
					return errProto
				}
				if !first {
					sb.WriteByte(',')
				}
				writeJSONString(sb, key)
				sb.WriteByte(':')
				if err := emitJSON(dec, sb); err != nil {
					return err
				}
			}
			_, err := dec.Token()
			sb.WriteByte('}')
			return err
		}
		sb.WriteByte('[')
		for first := true; dec.More(); first = false {
			if !first {
				sb.WriteByte(',')
			}
			if err := emitJSON(dec, sb); err != nil {
				return err
			}
		}
		_, err := dec.Token()
		sb.WriteByte(']')
		return err
	case string:
		writeJSONString(sb, t)
	case json.Number:
		sb.WriteString(t.String())
	case bool:
		fmt.Fprint(sb, t)
	case nil:
		sb.WriteString("null")
	}
	return nil
}

func writeJSONString(sb *strings.Builder, s string) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	sb.WriteString(strings.TrimSuffix(buf.String(), "\n"))
}
