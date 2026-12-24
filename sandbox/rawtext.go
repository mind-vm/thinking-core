package sandbox

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/dop251/goja/parser"
)

// rawOpen begins a raw text block. The quoted forms are what a shell or PHP
// author writes for the same thing.
var rawOpen = regexp.MustCompile(`^<<<(?:([A-Za-z_]\w*)|'([A-Za-z_]\w*)'|"([A-Za-z_]\w*)")[ \t]*\r?\n`)

// ExpandRawText turns the raw text blocks of a script into string literals:
//
//	writeFile("a.go", <<<END
//	var re = regexp.MustCompile(`-+`)
//	END
//	);
//
// A script writes source code, and source code is full of the characters that
// end or change a JavaScript string. Here nothing does: the text runs to the
// line that holds the chosen word and nothing else, so `END;` in the text is
// text. It ends with a line break, as a file does.
//
// It is an extension and not JavaScript, chosen because no JavaScript means
// anything by <<<, so no sound script changes. ExecuteTurn applies it; a host
// that reads a script itself, to check it, calls it first. Lines and the
// columns after a block stay where they were, so an error still points into the
// script its author wrote (docs/adr/0041).
func ExpandRawText(code string) (string, error) {
	if !strings.Contains(code, "<<<") || parses(code) {
		return code, nil // in a string or a comment, if at all
	}
	var out strings.Builder
	done := 0 // code up to here is in out
	var s codeScanner
	for i := 0; i < len(code); {
		if s.inCode() && strings.HasPrefix(code[i:], "<<<") {
			if m := rawOpen.FindStringSubmatch(code[i:]); m != nil {
				word := m[1] + m[2] + m[3]
				start := i + len(m[0])
				text, end, ok := rawBody(code[start:], word)
				if !ok {
					before := code[:i]
					// Line as the engine counts, below the wrapper's own first line.
					return "", fmt.Errorf("SyntaxError: Line %d:%d the text opened by <<<%s has no end: close it with a line that is only %s, not indented",
						strings.Count(before, "\n")+2, len(before)-strings.LastIndex(before, "\n"), word, word)
				}
				literal, err := json.Marshal(text)
				if err != nil {
					return "", err
				}
				end += start
				out.WriteString(code[done:i])
				out.Write(literal)
				out.WriteString(strings.Repeat("\n", strings.Count(code[i:end], "\n")))
				i, done = end, end
				s.prev = '"'
				continue
			}
		}
		i += s.step(code, i)
	}
	return out.String() + code[done:], nil
}

// rawBody returns the text before the line that is word, and where that line
// ends.
func rawBody(code, word string) (text string, end int, ok bool) {
	for at := 0; at <= len(code); {
		line, _, more := strings.Cut(code[at:], "\n")
		if strings.TrimRight(line, " \t\r") == word {
			return code[:at], at + len(line), true
		}
		if !more {
			break
		}
		at += len(line) + 1
	}
	return "", 0, false
}

func parses(code string) bool {
	_, err := parser.ParseFile(nil, "", "(function(){\n"+code+"\n})()", 0)
	return err == nil
}

// codeScanner walks a script that does not parse yet and knows whether it is in
// code or in a string, template, comment or regular expression.
type codeScanner struct {
	quote byte  // of the literal it is in, 0 for none
	depth int   // of braces
	subst []int // the depth each open ${ began at
	prev  byte  // the last byte of code that is not blank
}

func (s *codeScanner) inCode() bool { return s.quote == 0 }

// step reads what stands at i and returns its length.
func (s *codeScanner) step(code string, i int) int {
	c, rest := code[i], code[i:]
	if s.quote != 0 {
		switch {
		case c == '\\' && len(rest) > 1:
			return 2
		case c == s.quote:
			s.quote, s.prev = 0, c
		case c == '\n' && s.quote != '`':
			s.quote = 0 // a plain quote cannot span lines
		case s.quote == '`' && strings.HasPrefix(rest, "${"):
			s.subst = append(s.subst, s.depth)
			s.quote, s.prev = 0, '{'
			return 2
		}
		return 1
	}
	switch c {
	case ' ', '\t', '\r', '\n':
		return 1
	case '\'', '"', '`':
		s.quote = c
		return 1
	case '/':
		if strings.HasPrefix(rest, "//") {
			if n := strings.IndexByte(rest, '\n'); n >= 0 {
				return n
			}
			return len(rest)
		}
		if strings.HasPrefix(rest, "/*") {
			if n := strings.Index(rest[2:], "*/"); n >= 0 {
				return n + 4
			}
			return len(rest)
		}
		// Division follows a value, a regular expression does not. It matters
		// because one like /`/ would otherwise open a template.
		if s.prev == 0 || strings.IndexByte("(,=:[!&|?{};+-*%<>~^", s.prev) >= 0 {
			s.prev = c
			return regexpLen(rest)
		}
	case '{':
		s.depth++
	case '}':
		if n := len(s.subst); n > 0 && s.subst[n-1] == s.depth {
			s.subst = s.subst[:n-1]
			s.quote = '`'
			return 1
		}
		s.depth--
	}
	s.prev = c
	return 1
}

func regexpLen(rest string) int {
	class := false
	for i := 1; i < len(rest) && rest[i] != '\n'; i++ {
		switch rest[i] {
		case '\\':
			i++
		case '[':
			class = true
		case ']':
			class = false
		case '/':
			if !class {
				return i + 1
			}
		}
	}
	return 1
}
