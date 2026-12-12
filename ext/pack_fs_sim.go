package ext

import (
	"fmt"
	"io/fs"
	"os"
	"strings"
	"syscall"
	"testing/fstest"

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
		case "writeFile":
			return r.writeFile(c.String(0), c.String(1)), nil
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

func (t simTree) files() fstest.MapFS {
	m := fstest.MapFS{}
	for _, k := range t.st.Keys(simFilePrefix) {
		if v, _ := t.st.Get(k); v != nil {
			if s, ok := v.(string); ok {
				m[strings.TrimPrefix(k, simFilePrefix)] = &fstest.MapFile{Data: []byte(s), Mode: 0o644}
			}
		}
	}
	return m
}

func (t simTree) FS() fs.FS { return simFS{t.files()} }

func (t simTree) Stat(name string) (fs.FileInfo, error) {
	m := t.files()
	if err := simPathErr("statat", name, m); err != nil {
		return nil, err
	}
	return m.Stat(name)
}

func (t simTree) ReadFile(name string) ([]byte, error) {
	m := t.files()
	if err := simPathErr("openat", name, m); err != nil {
		return nil, err
	}
	return m.ReadFile(name)
}

func (t simTree) MkdirAll(string, os.FileMode) error { return nil }

func (t simTree) WriteFile(name string, data []byte, _ os.FileMode) error {
	return t.st.Put(simFilePrefix+name, string(data))
}

// simPathErr gives a missing path the text the OS gives through os.Root, so a
// model that learned to recover from "no such file or directory" recovers the
// same way in a simulation. nil means the path exists.
func simPathErr(op, name string, m fstest.MapFS) error {
	if _, err := m.Stat(name); err == nil {
		return nil
	}
	for dir := pathDir(name); dir != "."; dir = pathDir(dir) {
		if f, ok := m[dir]; ok && !f.Mode.IsDir() {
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

// simFS adapts a MapFS so the directory walk and listing report errors as the
// OS does.
type simFS struct{ m fstest.MapFS }

func (f simFS) Open(name string) (fs.File, error) {
	if err := simPathErr("openat", name, f.m); err != nil {
		return nil, err
	}
	return f.m.Open(name)
}

func (f simFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if err := simPathErr("openat", name, f.m); err != nil {
		return nil, err
	}
	if info, err := f.m.Stat(name); err == nil && !info.IsDir() {
		return nil, &fs.PathError{Op: "fdopendir", Path: name, Err: syscall.ENOTDIR}
	}
	return f.m.ReadDir(name)
}
