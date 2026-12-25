package workflow

import (
	"fmt"
	"sort"
	"strings"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/workflow/diagram"
	"github.com/mind-vm/thinking-core/workflow/mutant"
	"github.com/mind-vm/thinking-core/workflow/scriptcheck"
)

// LanguageJavaScript is the language of a definition that names none.
const LanguageJavaScript = "javascript"

// Language is what the engine has to know about the scripts of a workflow. It
// is a passage, not a plugin interface: workflows are to be written in Python,
// and this goes away together with JavaScript (docs/workflow/fachkonzept-sprachen.md).
//
// Everything behind the vocabulary stays one implementation. A language calls
// the same gated functions (wf.spawn, wf.wait, wf.signal, wf.approve, ...) in
// the same order for the same script, because the policy, the taint check, the
// commit, the replay of a waiting script and every scenario know a call by its
// name and its index.
type Language interface {
	// Check refuses a script that must not run: one that does not parse, that
	// calls an agent the definition does not declare, or that uses a word of
	// the vocabulary under another name.
	Check(code string, agents map[string]bool) error
	// Signals are the names the script waits for with signal().
	Signals(code string) ([]string, error)
	// Program is what the loop runs for the author's code. The run's state
	// holds the workflow's input under "input", and the output is what the
	// program gives to answer(), as JSON. The first line of the program is not
	// the author's and the second is their first: AuthorSites counts on it.
	Program(code string) string
	// Diagram draws the script (diagram.Draw). The runtime has to report calls,
	// with sandbox.SetCallSites, at the positions given there.
	Diagram(code string, o diagram.Options) (*diagram.Graph, error)
	// Mutants are the counter-tests of a proposed script: copies with one
	// decision deliberately wrong (package mutant). effects are the names of
	// the host's effects.
	Mutants(code string, effects []string) []mutant.Mutant
	// Catalog tells the assistant how to write a workflow: the vocabulary, and
	// what c lists, in the words of the language. It is all the assistant knows
	// of the language.
	Catalog(c Catalog) string
	// Scripts runs a program on the sandbox; nil is the loop's own JavaScript.
	// Of its methods only Run matters. The loop composes a prompt for every
	// run, so Protocol and API are called too, but no model reads them.
	Scripts() agentloop.Language
}

// javaScript is the language the engine grew up with. It only names what was
// there before, so that a second one has a place to stand.
type javaScript struct{}

func (javaScript) Check(code string, agents map[string]bool) error {
	if err := scriptcheck.CheckWorkflow(code, agents); err != nil {
		return err
	}
	// The sandbox runs the wrapped script through Check, so a script it would
	// refuse there is refused here. The author's own code is checked first
	// because its line numbers are the ones the author can read.
	if err := scriptcheck.Check(code); err != nil {
		return err
	}
	return scriptcheck.Check(wrapWorkflow(code))
}

func (javaScript) Signals(code string) ([]string, error) { return scriptcheck.Signals(code) }
func (javaScript) Diagram(code string, o diagram.Options) (*diagram.Graph, error) {
	return diagram.Generate(code, o)
}
func (javaScript) Program(code string) string { return wrapWorkflow(code) }
func (javaScript) Mutants(code string, effects []string) []mutant.Mutant {
	return mutant.Generate(code, effects)
}
func (javaScript) Catalog(c Catalog) string    { return renderCatalog(c) }
func (javaScript) Scripts() agentloop.Language { return nil }

// languageOf finds the language a definition is written in. It never guesses:
// a script run as the wrong language fails late and with a message about the
// wrong thing.
func languageOf(o *Options, d Definition) (Language, error) {
	if d.Language == "" || d.Language == LanguageJavaScript {
		return javaScript{}, nil
	}
	if l, ok := o.Languages[d.Language]; ok && l != nil {
		return l, nil
	}
	names := []string{LanguageJavaScript}
	for n := range o.Languages {
		names = append(names, n)
	}
	sort.Strings(names[1:])
	return nil, fmt.Errorf("the language %q is not one this program was built with; it knows: %s", d.Language, strings.Join(names, ", "))
}

// languageName is the language of a definition by its full name.
func languageName(l string) string {
	if l == "" {
		return LanguageJavaScript
	}
	return l
}

func inJavaScript(d Definition) bool { return d.Language == "" || d.Language == LanguageJavaScript }
