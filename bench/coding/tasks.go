// Package coding measures the agentloop CLI on coding tasks: a workspace
// whose tests fail, a prompt, and a test command that decides. Each run
// gets a fresh copy of the task, drives the real `agentloop run` binary
// against it, and records every model call to a tape (llm/tape), so a run
// that failed can be replayed and read turn by turn, and a whole earlier
// measurement can be replayed with no provider as a regression test of the
// harness.
//
// Two task formats load: a directory with a bench.json (prompt, protected
// files, test command), and an Exercism exercise as the Aider polyglot
// benchmark ships them (.docs/, .meta/config.json).
package coding

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Task is one coding task.
type Task struct {
	// ID names the task in results and on the command line.
	ID string
	// Dir is the task's source directory, copied for every run.
	Dir string
	// Prompt is the user message the agent gets.
	Prompt string
	// Protected are slash-separated globs, relative to the workspace, of
	// files the agent must leave as they were. Making a test pass by
	// editing the test is the failure a coding bench exists to catch.
	Protected []string
	// Exclude are relative paths not copied into the workspace: a
	// reference solution sitting next to the exercise would turn the task
	// into a copy.
	Exclude []string
	// Test is the argv run in the workspace after the agent; exit 0 passes.
	Test []string
}

// spec is bench.json.
type spec struct {
	Prompt    string   `json:"prompt"`
	Protected []string `json:"protected"`
	Exclude   []string `json:"exclude"`
	Test      []string `json:"test"`
}

// exercismConfig is the part of .meta/config.json the loader reads.
type exercismConfig struct {
	Files struct {
		Solution []string `json:"solution"`
		Test     []string `json:"test"`
		Editor   []string `json:"editor"`
	} `json:"files"`
}

// unscorable names Exercism exercises LoadTasks leaves out. In counter the
// exercise is to write counter_test.go, the very file the runner protects,
// so every honest attempt counted as an edited test.
var unscorable = map[string]bool{"counter": true}

// LoadTasks reads every task directly below root, sorted by ID. A
// directory that is neither format is an error rather than skipped: a task
// that silently drops out of a run changes what the numbers mean. The
// exercises in unscorable are the exception, by name.
func LoadTasks(root string) ([]Task, error) {
	ents, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var tasks []Task
	for _, e := range ents {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		t, err := LoadTask(filepath.Join(root, e.Name()))
		if err != nil {
			return nil, err
		}
		if _, err := os.Stat(filepath.Join(root, e.Name(), ".meta")); err == nil && unscorable[t.ID] {
			continue
		}
		tasks = append(tasks, t)
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].ID < tasks[j].ID })
	return tasks, nil
}

// LoadTask reads the task in dir.
func LoadTask(dir string) (Task, error) {
	id := filepath.Base(dir)
	if b, err := os.ReadFile(filepath.Join(dir, "bench.json")); err == nil {
		var s spec
		if err := json.Unmarshal(b, &s); err != nil {
			return Task{}, fmt.Errorf("%s/bench.json: %w", id, err)
		}
		if s.Prompt == "" || len(s.Test) == 0 {
			return Task{}, fmt.Errorf("%s/bench.json: prompt and test are required", id)
		}
		// bench.json describes the task to the runner, not to the agent.
		return Task{ID: id, Dir: dir, Prompt: s.Prompt, Protected: s.Protected, Exclude: append(s.Exclude, "bench.json"), Test: s.Test}, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return Task{}, err
	}
	if _, err := os.Stat(filepath.Join(dir, ".meta", "config.json")); err == nil {
		return loadExercism(dir)
	}
	return Task{}, fmt.Errorf("%s: neither a bench.json nor an Exercism exercise (.meta/config.json)", id)
}

// polyglotAddendum is the instruction the Aider polyglot benchmark appends
// to every exercise, kept word for word so the task reads the same. The
// harness differs from Aider's anyway: the agent may run the tests itself,
// where Aider shows the model their output after a first attempt, so the
// numbers are not comparable with its leaderboard.
const polyglotAddendum = "\n####\n\nUse the above instructions to modify the supplied files: %s\n" +
	"Don't change the names of existing functions or classes, as they may be referenced from other code like unit tests, etc.\n" +
	"Only use standard libraries, don't suggest installing any packages.\n"

func loadExercism(dir string) (Task, error) {
	id := filepath.Base(dir)
	b, err := os.ReadFile(filepath.Join(dir, ".meta", "config.json"))
	if err != nil {
		return Task{}, err
	}
	var c exercismConfig
	if err := json.Unmarshal(b, &c); err != nil {
		return Task{}, fmt.Errorf("%s/.meta/config.json: %w", id, err)
	}
	if len(c.Files.Solution) == 0 {
		return Task{}, fmt.Errorf("%s/.meta/config.json: no solution files", id)
	}
	// The same order Aider reads them in: the introduction sets the scene
	// the instructions refer to, and the append is the track's own notes.
	var prompt strings.Builder
	for _, name := range []string{"introduction.md", "instructions.md", "instructions.append.md"} {
		if b, err := os.ReadFile(filepath.Join(dir, ".docs", name)); err == nil {
			prompt.Write(b)
			prompt.WriteString("\n\n")
		}
	}
	if prompt.Len() == 0 {
		return Task{}, fmt.Errorf("%s: no .docs/instructions.md", id)
	}
	fmt.Fprintf(&prompt, polyglotAddendum, strings.Join(c.Files.Solution, " "))
	protected := append(append([]string{}, c.Files.Test...), c.Files.Editor...)
	return Task{
		ID: id, Dir: dir, Prompt: prompt.String(),
		Protected: append(protected, "go.mod"),
		// .meta holds the example solution; .docs is already the prompt.
		Exclude: []string{".meta", ".docs"},
		Test:    []string{"go", "test", "./..."},
	}, nil
}
