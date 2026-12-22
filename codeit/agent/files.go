package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/mind-vm/thinking-core/codeit/diff"
)

// changes remembers what files held before the agent first wrote them, since
// the session was opened. What a command changed is not seen here; git shows
// that.
type changes struct {
	mu     sync.Mutex
	before map[string]original
}

type original struct {
	text string
	new  bool
	// note says why there is no text to compare with.
	note string
}

// note is called before a write and keeps the first state only.
func (c *changes) note(root *os.Root, rel string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, known := c.before[rel]; known {
		return
	}
	if c.before == nil {
		c.before = map[string]original{}
	}
	var o original
	switch b, err := readLimited(root, rel); {
	case errors.Is(err, fs.ErrNotExist):
		o.new = true
	case err != nil:
		o.note = err.Error()
	default:
		o.text = b
	}
	c.before[rel] = o
}

// Changes compares the files the agent wrote with what they held before, by
// path. A file that is back to its old text is left out.
func (a *Agent) Changes() []Preview {
	a.changes.mu.Lock()
	defer a.changes.mu.Unlock()
	var out []Preview
	for rel, o := range a.changes.before {
		p := Preview{Path: rel, New: o.new, Note: o.note}
		if p.Note == "" {
			now, err := readLimited(a.root, rel)
			switch {
			case errors.Is(err, fs.ErrNotExist) && o.new:
				continue // made and removed again
			case errors.Is(err, fs.ErrNotExist):
				p.Note = "deleted"
			case err != nil:
				p.Note = err.Error()
			case now == o.text && !o.new:
				continue
			}
			if p.Note == "" || p.Note == "deleted" {
				p.Hunks = diff.Texts(o.text, now, previewContext)
				p.Added, p.Removed = diff.Count(p.Hunks)
			}
		}
		out = append(out, p)
	}
	slices.SortFunc(out, func(x, y Preview) int { return strings.Compare(x.Path, y.Path) })
	return out
}

// ReadFile returns a text file of the workspace for showing it. Like the
// agent's own functions it cannot leave the workspace, through a link either.
func (a *Agent) ReadFile(rel string) (string, error) { return readLimited(a.root, rel) }

func readLimited(root *os.Root, rel string) (string, error) {
	info, err := root.Stat(rel)
	if err != nil {
		return "", err
	}
	switch {
	case !info.Mode().IsRegular():
		return "", errors.New("not a regular file") // a pipe would block
	case info.Size() > maxPreviewBytes:
		return "", fmt.Errorf("too large to show: %d bytes", info.Size())
	}
	b, err := root.ReadFile(rel)
	if err != nil {
		return "", err
	}
	if !text(string(b)) {
		return "", fmt.Errorf("not a text file: %d bytes", len(b))
	}
	return string(b), nil
}

// maxFiles bounds the listing of a workspace without git, where nothing says
// what is generated.
const maxFiles = 20000

// Files lists the workspace's files with forward slashes, sorted. Inside a
// git checkout these are the tracked and the not ignored ones.
func (a *Agent) Files(ctx context.Context) ([]string, error) {
	list, err := gitFiles(ctx, a.cfg.Root)
	if err != nil {
		list, err = walkFiles(a.root)
	}
	slices.Sort(list)
	return slices.Compact(list), err
}

func gitFiles(ctx context.Context, root string) ([]string, error) {
	ls := func(args ...string) ([]string, error) {
		args = append([]string{"--no-optional-locks", "-C", root, "ls-files", "-z"}, args...)
		out, err := exec.CommandContext(ctx, "git", args...).Output()
		if err != nil || len(out) == 0 {
			return nil, err
		}
		return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"), nil
	}
	all, err := ls("--cached", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	gone, err := ls("--deleted")
	if err != nil {
		return nil, err
	}
	deleted := map[string]bool{}
	for _, g := range gone {
		deleted[g] = true
	}
	return slices.DeleteFunc(all, func(f string) bool { return deleted[f] }), nil
}

func walkFiles(root *os.Root) ([]string, error) {
	var out []string
	err := fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return nil // one unreadable directory does not hide the rest
		case d.IsDir() && path != "." && (strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules"):
			return fs.SkipDir
		case !d.IsDir():
			if out = append(out, filepath.ToSlash(path)); len(out) == maxFiles {
				return fs.SkipAll
			}
		}
		return nil
	})
	return out, err
}
