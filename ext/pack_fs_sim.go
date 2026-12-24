package ext

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/mind-vm/thinking-core/sandbox"
)

// The workspace in a simulation is a virtual file system over SimState: a
// file is the string at the key "workspace/<rel>", and a directory exists
// because some file lies under it. A scenario seeds the files it wants the
// agent to find; a simulated writeFile or editFile changes only that world,
// so a later readFile sees the change and the real project is never touched.
//
// The simulation runs the real pack's own code (the same functions the
// handlers run) against a different backend instead of a second
// implementation. Two reasons: the results and error texts the model sees must
// be the ones it would see in production, or a simulation proves nothing about
// the prompt; and a copy of glob's "**" matching or editFile's counting rule
// would drift the first time either is fixed. The parity table in
// pack_fs_sim_test.go pins this against a real directory.
//
// Two limits, both deliberate. An empty directory cannot exist, because a
// directory is only implied by the files under it, so a script that expects
// to list a directory it just created with no file in it finds nothing. And a
// file is stored as a JSON string in SimState, so bytes that are not valid
// UTF-8 do not round-trip; base64 would keep them but make a seeded scenario
// unreadable, and a workspace of text is what an agent reads and writes.

const (
	simFilePrefix = "workspace/"
	// Read-before-write is state of the run, so it lives in the world: a
	// re-run of a script must see the same "has been read" answer.
	simReadPrefix = "workspace.read/"
)

// wsBackend is what the workspace operations need from a file tree. *os.Root
// satisfies it, which is how the real pack stays confined; simTree satisfies
// it over SimState.
type wsBackend interface {
	Stat(name string) (fs.FileInfo, error)
	ReadFile(name string) ([]byte, error)
	FS() fs.FS
	MkdirAll(name string, perm os.FileMode) error
	WriteFile(name string, data []byte, perm os.FileMode) error
}

// wsRun is one call's view of the workspace: the shared options plus the tree
// it runs against, and the SimState when simulated.
type wsRun struct {
	*workspace
	b   wsBackend
	sim *sandbox.SimState
}

func (w *workspace) real() *wsRun { return &wsRun{workspace: w, b: w.root} }

// runFor is the view Validate must use: Validate runs for real in a
// simulation, and reading the host there would make a simulated run depend on
// (and trip over) the machine it runs on.
func (w *workspace) runFor(c sandbox.Call) *wsRun {
	if st := c.Simulated(); st != nil {
		return w.simRun(st)
	}
	return w.real()
}

func (w *workspace) simRun(st *sandbox.SimState) *wsRun {
	return &wsRun{workspace: w, b: simTree{st: st}, sim: st}
}

// simFail carries a would-be thrown error out of the shared operations. They
// signal failure by panicking a goja error, which only means something in a
// real run; a simulation recovers this instead and returns it as the call's
// error, with the same text.
type simFail struct{ err error }

func (w *wsRun) throw(format string, args ...any) {
	err := fmt.Errorf(format, args...)
	if w.sim != nil {
		panic(simFail{err})
	}
	panic(w.rt.NewGoError(err))
}

func (w *wsRun) markRead(rel string) {
	if w.sim == nil {
		w.workspace.markRead(rel)
		return
	}
	_ = w.sim.Put(simReadPrefix+rel, true)
}

// knows is markRead for a path as the script gave it.
func (w *wsRun) knows(name string) {
	if rel, err := w.rel(name); err == nil {
		w.markRead(rel)
	}
}

func (w *wsRun) wasRead(rel string) bool {
	if w.read[rel] { // PreRead
		return true
	}
	if w.sim == nil {
		return false
	}
	v, _ := w.sim.Get(simReadPrefix + rel)
	return v == true
}

// beforeWrite is the host's hook to record the state a change is compared
// against; it typically reads the real file, which a simulated write does not
// touch.
func (w *wsRun) beforeWrite(rel string) {
	if w.sim == nil {
		w.workspace.beforeWrite(rel)
	}
}

// simulateFor returns the FuncSpec.Simulate of one workspace function.
func (w *workspace) simulateFor(name string) func(sandbox.Call, *sandbox.SimState) (any, error) {
	return func(c sandbox.Call, st *sandbox.SimState) (res any, err error) {
		r := w.simRun(st)
		defer func() {
			if p := recover(); p != nil {
				f, ok := p.(simFail)
				if !ok {
					panic(p)
				}
				res, err = nil, f.err
			}
		}()
		switch name {
		case "readFile":
			return r.readFile(c.String(0), c.Map(1)), nil
		case "readFiles":
			return r.readFiles(pathList(c.Arg(0))), nil
		case "writeFile":
			text, err := FileText(c.Arg(1))
			if err != nil {
				return nil, fmt.Errorf("writeFile: %w", err)
			}
			return r.writeFile(c.String(0), text), nil
		case "editFile":
			return r.editFile(c.String(0), c.String(1), c.String(2), c.Map(3)), nil
		case "listDir":
			return r.listDir(c.String(0)), nil
		case "glob":
			return r.globFiles(c.String(0)), nil
		case "grep":
			return r.grep(c.String(0), c.Map(1)), nil
		}
		return nil, sandbox.ErrNoSimulation
	}
}

// simTree is the virtual file tree. It is rebuilt from the state on each use:
// the world is small and a stale copy would be a second source of truth.
type simTree struct{ st *sandbox.SimState }

func (t simTree) files() simFS {
	m := simFS{}
	for _, k := range t.st.Keys(simFilePrefix) {
		if v, _ := t.st.Get(k); v != nil {
			if s, ok := v.(string); ok {
				m[strings.TrimPrefix(k, simFilePrefix)] = s
			}
		}
	}
	return m
}

func (t simTree) FS() fs.FS { return t.files() }

func (t simTree) Stat(name string) (fs.FileInfo, error) {
	m := t.files()
	if err := m.missing("statat", name); err != nil {
		return nil, err
	}
	return m.info(name), nil
}

func (t simTree) ReadFile(name string) ([]byte, error) {
	m := t.files()
	if err := m.missing("openat", name); err != nil {
		return nil, err
	}
	if m.isDir(name) {
		return nil, &fs.PathError{Op: "read", Path: name, Err: syscall.EISDIR}
	}
	return []byte(m[name]), nil
}

func (t simTree) MkdirAll(string, os.FileMode) error { return nil }

func (t simTree) WriteFile(name string, data []byte, _ os.FileMode) error {
	return t.st.Put(simFilePrefix+name, string(data))
}

// simFS is a read-only fs.FS over the files of the world (path to content).
// It is written here rather than taken from testing/fstest so the production
// package does not carry the testing tree. Directories are implied by the
// files under them.
type simFS map[string]string

func (m simFS) isDir(name string) bool {
	if name == "." {
		return true
	}
	prefix := name + "/"
	for k := range m {
		if strings.HasPrefix(k, prefix) {
			return true
		}
	}
	return false
}

// missing gives a missing path the text the OS gives through os.Root, so a
// model that learned to recover from "no such file or directory" recovers the
// same way in a simulation. nil means the path exists.
func (m simFS) missing(op, name string) error {
	if _, ok := m[name]; ok || m.isDir(name) {
		return nil
	}
	for dir := pathDir(name); dir != "."; dir = pathDir(dir) {
		if _, ok := m[dir]; ok {
			return &fs.PathError{Op: op, Path: name, Err: syscall.ENOTDIR}
		}
	}
	return &fs.PathError{Op: op, Path: name, Err: syscall.ENOENT}
}

func pathDir(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[:i]
	}
	return "."
}

type simInfo struct {
	name string
	size int64
	dir  bool
}

func (i simInfo) Name() string { return i.name }
func (i simInfo) Size() int64  { return i.size }
func (i simInfo) Mode() fs.FileMode {
	if i.dir {
		return fs.ModeDir | 0o755
	}
	return 0o644
}
func (i simInfo) ModTime() time.Time { return time.Time{} }
func (i simInfo) IsDir() bool        { return i.dir }
func (i simInfo) Sys() any           { return nil }

func (m simFS) info(name string) fs.FileInfo {
	base := name
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		base = name[i+1:]
	}
	if m.isDir(name) {
		return simInfo{name: base, dir: true}
	}
	return simInfo{name: base, size: int64(len(m[name]))}
}

func (m simFS) Stat(name string) (fs.FileInfo, error) {
	if err := m.missing("statat", name); err != nil {
		return nil, err
	}
	return m.info(name), nil
}

func (m simFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if err := m.missing("openat", name); err != nil {
		return nil, err
	}
	if !m.isDir(name) {
		return nil, &fs.PathError{Op: "fdopendir", Path: name, Err: syscall.ENOTDIR}
	}
	prefix := ""
	if name != "." {
		prefix = name + "/"
	}
	seen := map[string]bool{}
	var out []fs.DirEntry
	for k := range m {
		rest, ok := strings.CutPrefix(k, prefix)
		if !ok {
			continue
		}
		child, _, _ := strings.Cut(rest, "/")
		if seen[child] {
			continue
		}
		seen[child] = true
		cp := prefix + child // a nested child is a directory by implication
		out = append(out, fs.FileInfoToDirEntry(m.info(cp)))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out, nil
}

func (m simFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "openat", Path: name, Err: fs.ErrInvalid}
	}
	if err := m.missing("openat", name); err != nil {
		return nil, err
	}
	if m.isDir(name) {
		entries, _ := m.ReadDir(name)
		return &simDirFile{info: m.info(name), entries: entries}, nil
	}
	return &simFile{info: m.info(name), r: strings.NewReader(m[name])}, nil
}

type simFile struct {
	info fs.FileInfo
	r    *strings.Reader
}

func (f *simFile) Stat() (fs.FileInfo, error) { return f.info, nil }
func (f *simFile) Read(b []byte) (int, error) { return f.r.Read(b) }
func (f *simFile) Close() error               { return nil }

type simDirFile struct {
	info    fs.FileInfo
	entries []fs.DirEntry
}

func (d *simDirFile) Stat() (fs.FileInfo, error) { return d.info, nil }
func (d *simDirFile) Close() error               { return nil }
func (d *simDirFile) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: d.info.Name(), Err: syscall.EISDIR}
}

func (d *simDirFile) ReadDir(n int) ([]fs.DirEntry, error) {
	if n <= 0 || n >= len(d.entries) {
		out := d.entries
		d.entries = nil
		if n > 0 && len(out) == 0 {
			return nil, io.EOF
		}
		return out, nil
	}
	out := d.entries[:n]
	d.entries = d.entries[n:]
	return out, nil
}
