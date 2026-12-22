package agent

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
)

// checkpoint is what the files one run wrote held before it, and after it.
type checkpoint struct {
	before map[string]snapshot
	after  map[string]snapshot
}

type snapshot struct {
	data    []byte
	mode    fs.FileMode
	missing bool
	// err says why the state is not known.
	err error
}

// maxUndoBytes is the largest file a checkpoint keeps.
const maxUndoBytes = 16 << 20

func take(root *os.Root, rel string) snapshot {
	info, err := root.Stat(rel)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return snapshot{missing: true}
	case err != nil:
		return snapshot{err: err}
	case !info.Mode().IsRegular():
		return snapshot{err: errors.New("not a regular file")}
	case info.Size() > maxUndoBytes:
		return snapshot{err: fmt.Errorf("too large to keep: %d bytes", info.Size())}
	}
	b, err := root.ReadFile(rel)
	return snapshot{data: b, mode: info.Mode().Perm(), err: err}
}

func (s snapshot) same(o snapshot) bool {
	return s.err == nil && o.err == nil && s.missing == o.missing && bytes.Equal(s.data, o.data)
}

// keep is called before each write of a run.
func (a *Agent) keep(rel string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.current == nil {
		return
	}
	if _, known := a.current.before[rel]; !known {
		a.current.before[rel] = take(a.root, rel)
	}
}

// seal ends the run's checkpoint with what the run left behind.
func (a *Agent) seal() {
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.current
	if a.current = nil; c == nil || len(c.before) == 0 {
		return
	}
	for rel := range c.before {
		c.after[rel] = take(a.root, rel)
	}
	a.checkpoints = append(a.checkpoints, c)
}

// ErrNothingToUndo is returned by Undo when no run is left that wrote a file.
var ErrNothingToUndo = errors.New("the agent has changed no file that could be undone")

// Undo puts the files of the last run that wrote any back to what they held
// before it, and returns their paths. Nothing is touched when one of them
// changed since: that is someone's work. What commands did stays, and the
// next message tells the model what was taken back.
func (a *Agent) Undo() ([]string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.busy {
		return nil, ErrBusy
	}
	n := len(a.checkpoints)
	if n == 0 {
		return nil, ErrNothingToUndo
	}
	c := a.checkpoints[n-1]
	var paths, blocked []string
	for rel, was := range c.before {
		switch now := take(a.root, rel); {
		case was.err != nil:
			blocked = append(blocked, fmt.Sprintf("%s (%v)", rel, was.err))
		case !now.same(c.after[rel]):
			blocked = append(blocked, rel+" (changed since)")
		case !now.same(was):
			paths = append(paths, rel)
		}
	}
	if len(blocked) > 0 {
		slices.Sort(blocked)
		return nil, fmt.Errorf("nothing was undone, because of %s", strings.Join(blocked, ", "))
	}
	slices.Sort(paths)
	for i, rel := range paths {
		if err := c.before[rel].restore(a.root, rel); err != nil {
			return paths[:i], fmt.Errorf("undo stopped at %s: %w", rel, err)
		}
	}
	a.checkpoints = a.checkpoints[:n-1]
	if len(paths) == 0 {
		return nil, ErrNothingToUndo
	}
	a.undone = append(a.undone, paths...)
	return paths, nil
}

func (s snapshot) restore(root *os.Root, rel string) error {
	if s.missing {
		return root.Remove(rel)
	}
	if err := root.WriteFile(rel, s.data, s.mode); err != nil {
		return err
	}
	return root.Chmod(rel, s.mode)
}

// withUndone tells the model about files taken back since its last run. It
// still believes in its edits: they are in the conversation. As part of the
// message it is stored and stays true for every later run.
func (a *Agent) withUndone(message string) string {
	if len(a.undone) == 0 {
		return message
	}
	slices.Sort(a.undone)
	note := fmt.Sprintf("(I undid your last changes to %s. The files are as they were before.)", strings.Join(slices.Compact(a.undone), ", "))
	a.undone = nil
	return note + "\n\n" + message
}
