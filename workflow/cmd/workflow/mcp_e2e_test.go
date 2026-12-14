//go:build !windows

package main_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

func principalToken(t *testing.T, st *stack, name, roles string) string {
	t.Helper()
	for _, l := range strings.Split(st.run("principal", "create", "--tenant", st.tenant, "--name", name, "--roles", roles), "\n") {
		if v, ok := strings.CutPrefix(l, "token="); ok {
			return v
		}
	}
	t.Fatal("principal create printed no token")
	return ""
}

// TestMCPStdio runs the real binary as an MCP server. Anything that is not a
// JSON-RPC message on its stdout breaks every client, so the test reads the
// raw bytes as well as speaking the protocol.
func TestMCPStdio(t *testing.T) {
	st := newStackOn(t, "", "", fakellm.NewByModel(t, nil))
	tok := principalToken(t, st, "ops", "mcp.contents,mcp.ops")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// Through the SDK's own command transport: the way a client launches it.
	cmd := exec.Command(st.realBin, "mcp", "--tools", "read,contents,ops")
	cmd.Env = append(os.Environ(), append(st.env, "WORKFLOW_MCP_TOKEN="+tok)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "e2e", Version: "1"}, nil).Connect(ctx, &sdk.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatalf("connect: %v\n%s", err, stderr.String())
	}
	var names []string
	for tl, err := range cs.Tools(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, tl.Name)
	}
	for _, want := range []string{"instances_list", "instance_detail", "start_instance", "kill"} {
		if !strings.Contains(strings.Join(names, " "), want) {
			t.Errorf("tools/list lacks %s: %v", want, names)
		}
	}
	res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: "start_instance", Arguments: map[string]any{"definition": "mailer", "input": "hello"}})
	if err != nil || res.IsError {
		t.Fatalf("start_instance: %v %+v", err, res)
	}
	res, err = cs.CallTool(ctx, &sdk.CallToolParams{Name: "instances_list", Arguments: map[string]any{"origin": "mcp"}})
	if err != nil || res.IsError || !strings.Contains(res.Content[0].(*sdk.TextContent).Text, `"origin":"mcp"`) {
		t.Fatalf("instances_list: %v %+v", err, res)
	}
	_ = cs.Close()
	if !strings.Contains(stderr.String(), `"session"`) {
		t.Errorf("the session id is not on stderr: %s", stderr.String())
	}

	// The raw bytes: every stdout line is a JSON-RPC message.
	cmd = exec.Command(st.realBin, "mcp")
	cmd.Env = append(os.Environ(), append(st.env, "WORKFLOW_MCP_TOKEN="+principalToken(t, st, "author", "author"))...)
	stdin, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	for _, m := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"raw","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"instances_list","arguments":{}}}`,
	} {
		if _, err := io.WriteString(stdin, m+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	sc := bufio.NewScanner(out)
	sc.Buffer(nil, 4<<20)
	lines := 0
	// Three requests carry an id; once all three are answered the client is
	// done and closes stdin, which is how the server is told to end.
	for lines < 3 && sc.Scan() {
		var msg map[string]any
		if err := json.Unmarshal(sc.Bytes(), &msg); err != nil || msg["jsonrpc"] != "2.0" {
			t.Errorf("stdout has a line that is not JSON-RPC: %q", sc.Text())
		}
		lines++
	}
	_ = stdin.Close()
	for sc.Scan() {
		var msg map[string]any
		if err := json.Unmarshal(sc.Bytes(), &msg); err != nil || msg["jsonrpc"] != "2.0" {
			t.Errorf("stdout has a line that is not JSON-RPC: %q", sc.Text())
		}
	}
	if lines < 3 {
		t.Errorf("only %d responses", lines)
	}
	_ = cmd.Wait()
}

// The launch refuses what would make a misleading server, and says what to do.
func TestMCPRefusals(t *testing.T) {
	st := newStackOn(t, "", "", fakellm.NewByModel(t, nil))
	good := principalToken(t, st, "w", "author")
	run := func(env []string, args ...string) (int, string) {
		cmd := exec.Command(st.realBin, append([]string{"mcp"}, args...)...)
		cmd.Env = append(os.Environ(), append(st.env, env...)...)
		cmd.Stdin = strings.NewReader("")
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		err := cmd.Run()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		if out.Len() != 0 {
			t.Errorf("%v wrote to stdout: %q", args, out.String())
		}
		return code, errb.String()
	}
	for _, c := range []struct {
		name string
		env  []string
		args []string
		want string
	}{
		{"no token", nil, nil, "no token"},
		{"tenant token", []string{"WORKFLOW_MCP_TOKEN=" + st.token}, nil, "principal"},
		{"unknown token", []string{"WORKFLOW_MCP_TOKEN=nope"}, nil, "unknown or revoked"},
		{"no token flag", nil, []string{"--token", good}, "not defined"},
		{"tier without role", []string{"WORKFLOW_MCP_TOKEN=" + good}, []string{"--tools", "ops"}, "mcp.ops"},
		{"unknown tier", []string{"WORKFLOW_MCP_TOKEN=" + good}, []string{"--tools", "all"}, "unknown tool tier"},
		{"unknown pack", []string{"WORKFLOW_MCP_TOKEN=" + good}, []string{"--authoring-packs", "nonesuch"}, "nonesuch"},
	} {
		code, errText := run(c.env, c.args...)
		if code == 0 || !strings.Contains(errText, c.want) {
			t.Errorf("%s: exit %d, stderr %q, want non-zero naming %q", c.name, code, errText, c.want)
		}
	}
	tokFile := filepath.Join(t.TempDir(), "tok")
	if err := os.WriteFile(tokFile, []byte(good+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, errText := run(nil, "--token-file", tokFile); code != 0 {
		t.Errorf("--token-file: exit %d: %s", code, errText)
	}

	// A schema from before migration 0028.
	if _, err := st.pool.Exec(context.Background(), `ALTER TABLE agents DROP COLUMN origin CASCADE`); err != nil {
		t.Fatal(err)
	}
	if code, errText := run([]string{"WORKFLOW_MCP_TOKEN=" + good}); code == 0 || !strings.Contains(errText, "workflow migrate") {
		t.Errorf("old schema: exit %d, stderr %q", code, errText)
	}
}
