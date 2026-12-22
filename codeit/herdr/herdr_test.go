package herdr

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// server records requests like herdr's socket takes them.
func server(t *testing.T) (env func(string) string, got chan map[string]any) {
	t.Helper()
	// Not t.TempDir: a socket path may have about 100 characters.
	dir, err := os.MkdirTemp("/tmp", "hd")
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { l.Close() })
	got = make(chan map[string]any, 100)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(c).ReadBytes('\n')
			var m map[string]any
			_ = json.Unmarshal(line, &m)
			got <- m
			fmt.Fprintf(c, `{"id":%q,"result":{}}`+"\n", m["id"])
			c.Close()
		}
	}()
	return func(k string) string {
		return map[string]string{"HERDR_ENV": "1", "HERDR_SOCKET_PATH": sock, "HERDR_PANE_ID": "p1"}[k]
	}, got
}

func next(t *testing.T, got chan map[string]any) (method string, p map[string]any) {
	t.Helper()
	select {
	case m := <-got:
		return m["method"].(string), m["params"].(map[string]any)
	case <-time.After(3 * time.Second):
		t.Fatal("herdr heard nothing")
		return "", nil
	}
}

func TestReportsAndRelease(t *testing.T) {
	env, got := server(t)
	r := New(env)
	r.Session("s1")
	method, p := next(t, got)
	if method != "pane.report_agent" || p["state"] != "idle" || p["pane_id"] != "p1" || p["agent"] != "codeit" || p["agent_session_id"] != "s1" ||
		fmt.Sprint(p["resume_argv"]) != "[codeit --session s1]" {
		t.Errorf("first report: %s %v", method, p)
	}
	seq := p["seq"].(float64)
	r.Report(Blocked, "Run it?")
	_, p = next(t, got)
	if p["state"] != "blocked" || p["message"] != "Run it?" || p["seq"].(float64) < seq {
		t.Errorf("blocked: %v", p)
	}
	r.Report(Blocked, "Run it?") // nothing new
	r.Close()
	r.Close()
	r.Report(Working, "")
	if method, p = next(t, got); method != "pane.release_agent" || p["state"] != nil {
		t.Errorf("last: %s %v", method, p)
	}
	if len(got) != 0 {
		t.Errorf("%d more requests", len(got))
	}
}

func TestOutsideHerdrNothingHappens(t *testing.T) {
	r := New(func(string) string { return "" })
	if r != nil {
		t.Fatal("a reporter without herdr")
	}
	r.Session("x")
	r.Report(Working, "")
	r.Close()
}

// A herdr that is gone, or takes the connection and never answers, must not
// hold up the session.
func TestADeadHerdrIsNoObstacle(t *testing.T) {
	env, _ := server(t)
	dead := strings.TrimSuffix(env("HERDR_SOCKET_PATH"), "s") + "gone"
	r := New(func(k string) string {
		if k == "HERDR_SOCKET_PATH" {
			return dead
		}
		return env(k)
	})
	start := time.Now()
	for range 100 {
		r.Report(Working, "")
		r.Report(Idle, "")
	}
	r.Close()
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %s", d)
	}
}
