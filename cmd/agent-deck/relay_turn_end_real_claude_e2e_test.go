package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// End-to-end tests of the reply relay with the real Claude Code CLI against a
// fake model server: a sibling sends a Claude child a task, the child writes
// interim text, runs a tool call and only then writes its final text. The
// sender's reply is the turn's end:
//   - a long tool call (the hook aged past the fast-path window, as a
//     two-minute command leaves it) makes no reply record mid-turn, and the
//     end_turn record is the one reply;
//   - a real mid-turn stop (a permission prompt) reports the open turn marked
//     mid-turn, and the end_turn record then replaces it while pending.
//
// The Claude binary comes from AGENTDECK_E2E_CLAUDE_BIN (the relay-e2e
// workflow installs the pinned Claude Code); without it the tests skip.

const relayE2EProfile = "e2erelay"

// relayModel is the fake Anthropic Messages API. A request whose prompt
// names a part gets that part's script: interim text and one Bash call, then,
// once the tool result comes back, the final text after finalDelay.
type relayModel struct {
	srv        *httptest.Server
	mu         sync.Mutex
	command    map[string]string // part -> Bash command
	finalDelay time.Duration
	finals     map[string]int // part -> final replies sent
}

func newRelayModel(t *testing.T) *relayModel {
	t.Helper()
	m := &relayModel{command: map[string]string{}, finals: map[string]int{}, finalDelay: 3 * time.Second}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *relayModel) final(part string) string {
	return part + " FINAL the release branch is pushed."
}
func (m *relayModel) interim(part string) string {
	return part + " INTERIM gate green. A live run here, then the commit:"
}

func (m *relayModel) serve(w http.ResponseWriter, r *http.Request) {
	if strings.Contains(r.URL.Path, "count_tokens") {
		_, _ = fmt.Fprint(w, `{"input_tokens":100}`)
		return
	}
	var q struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	part, toolResult := "", false
	for _, msg := range q.Messages {
		for _, p := range []string{"PART-HOLD", "PART-STOP"} {
			if strings.Contains(string(msg.Content), p) {
				part = p
			}
		}
	}
	if n := len(q.Messages); n > 0 && q.Messages[n-1].Role == "user" {
		toolResult = strings.Contains(string(q.Messages[n-1].Content), "tool_result")
	}
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	emit := func(event string, data any) {
		b, _ := json.Marshal(data)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
		if flusher != nil {
			flusher.Flush()
		}
	}
	text := func(index int, s string) {
		emit("content_block_start", map[string]any{"type": "content_block_start", "index": index, "content_block": map[string]any{"type": "text", "text": ""}})
		emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": index, "delta": map[string]any{"type": "text_delta", "text": s}})
		emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": index})
	}
	emit("message_start", map[string]any{"type": "message_start", "message": map[string]any{
		"id": fmt.Sprintf("msg_%d", time.Now().UnixNano()), "type": "message", "role": "assistant", "model": q.Model,
		"content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": map[string]int{"input_tokens": 100, "output_tokens": 0}}})
	reason := "end_turn"
	switch {
	case part == "" || len(q.Tools) == 0:
		text(0, "ok")
	case !toolResult:
		m.mu.Lock()
		command := m.command[part]
		m.mu.Unlock()
		text(0, m.interim(part))
		input, _ := json.Marshal(map[string]any{"command": command, "description": "Live run", "timeout": 600000})
		emit("content_block_start", map[string]any{"type": "content_block_start", "index": 1, "content_block": map[string]any{
			"type": "tool_use", "id": fmt.Sprintf("toolu_%d", time.Now().UnixNano()), "name": "Bash", "input": map[string]any{}}})
		emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": 1, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(input)}})
		emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": 1})
		reason = "tool_use"
	default:
		time.Sleep(m.finalDelay) // the model request after a tool result, still mid-turn
		text(0, m.final(part))
		m.mu.Lock()
		m.finals[part]++
		m.mu.Unlock()
	}
	emit("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": reason, "stop_sequence": nil}, "usage": map[string]int{"output_tokens": 5}})
	emit("message_stop", map[string]any{"type": "message_stop"})
}

func (m *relayModel) setCommand(part, command string) {
	m.mu.Lock()
	m.command[part] = command
	m.mu.Unlock()
}

func (m *relayModel) finalsSent(part string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.finals[part]
}

type relayEnv struct {
	*issue2530Env
	model *relayModel
}

func newRelayEnv(t *testing.T) *relayEnv {
	t.Helper()
	claude := os.Getenv("AGENTDECK_E2E_CLAUDE_BIN")
	if claude == "" {
		t.Skip("set AGENTDECK_E2E_CLAUDE_BIN to a Claude Code binary (the relay-e2e workflow does)")
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("requires tmux")
	}
	e := &relayEnv{issue2530Env: newIssue2530Env(t), model: newRelayModel(t)}
	t.Cleanup(e.killDetached)
	// Claude's hooks run `agent-deck hook-handler` by name: the binary under
	// test must be the first agent-deck on the PATH its panes inherit.
	e.bin = agentDeckBinaryAs(t, "agent-deck")
	for i, kv := range e.env {
		if strings.HasPrefix(kv, "PATH=") {
			e.env[i] = "PATH=" + filepath.Dir(e.bin) + string(os.PathListSeparator) + strings.TrimPrefix(kv, "PATH=")
		}
	}
	e.env = append(e.env,
		"ANTHROPIC_BASE_URL="+e.model.srv.URL,
		"ANTHROPIC_API_KEY=e2e-dummy-key",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"DISABLE_AUTOUPDATER=1",
		"TERM=xterm-256color",
	)
	cfgDir := filepath.Join(e.root, "config", "agent-deck")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(cfgDir, "config.toml"), fmt.Sprintf("[claude]\ncommand = %q\ndangerous_mode = false\n", claude), 0o600)
	e.cliRelay("hooks", "install")
	return e
}

// diagnoseOnFailure logs, when the test fails, what the relay saw: the child's
// pane, its hook file, the fake model's finals, the sender's inbox and every
// log and journal under the test root.
func (e *relayEnv) diagnoseOnFailure(sender, child relaySession, part string) {
	e.t.Cleanup(func() {
		if !e.t.Failed() {
			return
		}
		e.t.Logf("pane of %s:\n%s", child.id, e.paneOf(child))
		if p := e.hookPath(child); p != "" {
			b, _ := os.ReadFile(p)
			e.t.Logf("hook file %s: %s", p, b)
		}
		e.t.Logf("finals sent for %s: %d", part, e.model.finalsSent(part))
		peek := exec.Command(e.bin, "-p", relayE2EProfile, "inbox", "peek", sender.id, "--json")
		peek.Env = e.env
		out, _ := peek.CombinedOutput()
		e.t.Logf("sender inbox: %s", out)
		_ = filepath.WalkDir(e.root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || filepath.Base(filepath.Dir(p)) == "proj" {
				return nil
			}
			n := d.Name()
			if strings.HasSuffix(n, ".log") || strings.HasSuffix(n, ".jsonl") || strings.Contains(p, "turn") || strings.Contains(p, "inbox") {
				b, _ := os.ReadFile(p)
				if len(b) > 16<<10 {
					b = b[len(b)-16<<10:]
				}
				e.t.Logf("%s:\n%s", strings.TrimPrefix(p, e.root), b)
			}
			return nil
		})
	})
}

func (e *relayEnv) cliRelay(args ...string) string {
	return e.cliRelayEnv(nil, args...)
}

func (e *relayEnv) cliRelayEnv(extra []string, args ...string) string {
	e.t.Helper()
	cmd := exec.Command(e.bin, append([]string{"-p", relayE2EProfile}, args...)...)
	cmd.Env = append(append([]string{}, e.env...), extra...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		e.t.Fatalf("agent-deck %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// project makes a trusted project directory; allowBash lets the child run
// Bash without a permission prompt.
func (e *relayEnv) project(name string, allowBash bool) string {
	e.t.Helper()
	dir := filepath.Join(e.root, "proj", name)
	if err := os.MkdirAll(filepath.Join(dir, ".claude"), 0o700); err != nil {
		e.t.Fatal(err)
	}
	// Claude Code defaults to auto mode, which decides permission prompts
	// itself: pin the mode that asks.
	settings := `{"permissions":{"defaultMode":"default"}}`
	if allowBash {
		settings = `{"permissions":{"defaultMode":"default","allow":["Bash"]}}`
	}
	writeFile(e.t, filepath.Join(dir, ".claude", "settings.json"), settings, 0o600)
	statePath := filepath.Join(e.root, "home", ".claude.json")
	state := map[string]any{
		"hasCompletedOnboarding": true, "bypassPermissionsModeAccepted": true,
		"customApiKeyResponses": map[string]any{"approved": []string{"e2e-dummy-key"}, "rejected": []string{}},
		"projects":              map[string]any{},
	}
	if b, err := os.ReadFile(statePath); err == nil {
		_ = json.Unmarshal(b, &state) // a previous project's entry is kept
	}
	projects, _ := state["projects"].(map[string]any)
	if projects == nil {
		projects = map[string]any{}
	}
	projects[dir] = map[string]any{"hasTrustDialogAccepted": true, "hasCompletedProjectOnboarding": true}
	state["projects"] = projects
	b, _ := json.Marshal(state)
	writeFile(e.t, statePath, string(b), 0o600)
	return dir
}

type relaySession struct{ id, tmux string }

// add registers a session and, when start is set, starts it.
func (e *relayEnv) add(title, tool, dir string, start bool) relaySession {
	e.t.Helper()
	var added struct {
		ID string `json:"id"`
	}
	out := e.cliRelay("add", "-t", title, "-c", tool, "--no-parent", "--json", dir)
	if err := json.Unmarshal([]byte(out), &added); err != nil || added.ID == "" {
		e.t.Fatalf("add %s: %v\n%s", title, err, out)
	}
	if !start {
		return relaySession{id: added.ID}
	}
	e.cliRelay("session", "start", added.ID, "--json")
	var shown struct {
		TmuxSession string `json:"tmux_session"`
	}
	if err := json.Unmarshal([]byte(e.cliRelay("session", "show", added.ID, "--json")), &shown); err != nil || shown.TmuxSession == "" {
		e.t.Fatalf("session show %s: %v", title, err)
	}
	return relaySession{id: added.ID, tmux: shown.TmuxSession}
}

// addSender registers the sibling that sends the task. Only a Claude sender's
// send is tagged and routed the reply; it is never started, so no prompt
// drains its inbox and the records stay pending for peek.
func (e *relayEnv) addSender() relaySession {
	return e.add("sender", "claude", e.project("sender", false), false)
}

func (e *relayEnv) paneOf(s relaySession) string {
	capture := exec.Command("tmux", "capture-pane", "-p", "-t", s.tmux)
	capture.Env = e.env
	out, _ := capture.Output()
	return string(out)
}

func (e *relayEnv) waitPaneOf(s relaySession, what string, timeout time.Duration, ok func(string) bool) {
	e.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		p := e.paneOf(s)
		if ok(p) {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("pane never showed %s:\n%s", what, p)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// startTurn sends the child a task from the sender, as `session send` from
// inside the sender's session does.
func (e *relayEnv) startTurn(sender, child relaySession, part string) {
	e.t.Helper()
	e.waitPaneOf(child, "the Claude prompt", 60*time.Second, func(p string) bool { return strings.Contains(p, "❯") })
	e.cliRelayEnv([]string{"AGENTDECK_INSTANCE_ID=" + sender.id}, "session", "send", "--no-wait", child.id, part+": land the release branch")
	e.waitPaneOf(child, "the interim text", 60*time.Second, func(p string) bool { return strings.Contains(p, "INTERIM") })
}

// pass runs one notify-daemon pass.
func (e *relayEnv) pass() { e.cliRelay("notify-daemon", "--once") }

// replies is the sender's pending inbox narrowed to child.
func (e *relayEnv) replies(sender, child relaySession) []map[string]any {
	e.t.Helper()
	return childRecords(e.t, e.cliRelay("inbox", "peek", sender.id, "--json"), child.id)
}

// ageHook rewrites the child's hook status file as if its last event were
// received age ago: what a tool call longer than the hook fast-path window
// leaves on disk, without waiting that long.
func (e *relayEnv) ageHook(child relaySession, age time.Duration) {
	e.t.Helper()
	path := e.hookPath(child)
	if path == "" {
		e.t.Fatalf("no hook status file for %s under %s", child.id, e.root)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		e.t.Fatal(err)
	}
	var st map[string]any
	if err := json.Unmarshal(b, &st); err != nil {
		e.t.Fatalf("hook status %s: %v", path, err)
	}
	if st["status"] != "running" {
		e.t.Fatalf("mid tool call the hook says %v, want running: %s", st["status"], b)
	}
	st["ts"] = time.Now().Add(-age).Unix()
	out, _ := json.Marshal(st)
	writeFile(e.t, path, string(out), 0o600)
}

// hookPath is the child's hook status file, "" while none was written.
func (e *relayEnv) hookPath(child relaySession) string {
	var path string
	_ = filepath.WalkDir(e.root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && d.Name() == child.id+".json" && filepath.Base(filepath.Dir(p)) == "hooks" {
			path = p
		}
		return nil
	})
	return path
}

// hookEvent is the last hook event the child's status file records.
func (e *relayEnv) hookEvent(child relaySession) string {
	path := e.hookPath(child)
	if path == "" {
		return ""
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var st struct {
		Event string `json:"event"`
	}
	_ = json.Unmarshal(b, &st)
	return st.Event
}

func TestRelayTurnEndE2E_LongToolCallMakesNoMidTurnReply(t *testing.T) {
	e := newRelayEnv(t)
	part := "PART-HOLD"
	marker := filepath.Join(e.root, "release-tool")
	e.model.setCommand(part, fmt.Sprintf("while [ ! -e %s ]; do sleep 1; done; echo gate-done", marker))
	sender := e.addSender()
	child := e.add("worker", "claude", e.project("child", true), true)
	e.diagnoseOnFailure(sender, child, part)
	e.pass() // baseline

	e.startTurn(sender, child, part)
	issue2530WaitFor(t, 30*time.Second, "the PreToolUse hook of the tool call", func() bool { return e.hookEvent(child) == "PreToolUse" })
	// The tool call outlives the hook fast path: the pane decides from here.
	for i := 0; i < 4; i++ {
		e.ageHook(child, 3*time.Minute)
		e.pass()
		if got := e.replies(sender, child); len(got) != 0 {
			t.Fatalf("pass %d made a reply mid-turn: %v", i, got)
		}
		time.Sleep(time.Second)
	}

	writeFile(t, marker, "", 0o600) // the tool call ends; the model writes the final text
	var got []map[string]any
	issue2530WaitFor(t, 90*time.Second, "the end_turn reply", func() bool {
		e.pass()
		got = e.replies(sender, child)
		return len(got) > 0 && e.model.finalsSent(part) == 1
	})
	time.Sleep(2 * time.Second)
	e.pass()
	got = e.replies(sender, child)
	if len(got) != 1 {
		t.Fatalf("want exactly one reply, the end_turn one, got %d: %v", len(got), got)
	}
	r := got[0]
	if recordText(r) != e.model.final(part) || r["turn_text_interim"] == true || r["target_kind"] != "reply" ||
		r["trigger"] != "send" || r["from_id"] != sender.id {
		t.Fatalf("reply record: %v", r)
	}
}

func TestRelayTurnEndE2E_EndTurnSupersedesMidTurnStop(t *testing.T) {
	e := newRelayEnv(t)
	part := "PART-STOP"
	// A command that writes: Claude asks before it (a read-only echo it may run unasked).
	e.model.setCommand(part, "touch approved-run")
	sender := e.addSender()
	child := e.add("worker", "claude", e.project("child", false), true) // Bash asks for permission
	e.diagnoseOnFailure(sender, child, part)
	e.pass()

	e.startTurn(sender, child, part)
	issue2530WaitFor(t, 60*time.Second, "the permission prompt's hook", func() bool {
		ev := e.hookEvent(child)
		return ev == "PermissionRequest" || ev == "Notification"
	})
	var first []map[string]any
	issue2530WaitFor(t, 30*time.Second, "the mid-turn record", func() bool {
		e.pass()
		first = e.replies(sender, child)
		return len(first) > 0
	})
	if len(first) != 1 || first[0]["turn_text_interim"] != true || recordText(first[0]) != e.model.interim(part) {
		t.Fatalf("a permission prompt reports the open turn, marked mid-turn: %v", first)
	}
	peek := e.cliRelay("inbox", "peek", sender.id)
	if !strings.Contains(peek, "mid-turn text, not the final reply; read it with `agent-deck session output "+child.id+"`") {
		t.Fatalf("the mid-turn record does not say where the reply is:\n%s", peek)
	}

	// The hook fires before the dialog takes keys: answer "1. Yes" once the
	// dialog shows, again while it stays up.
	const dialog = "Do you want to proceed?"
	e.waitPaneOf(child, "the permission dialog", 30*time.Second, func(p string) bool { return strings.Contains(p, dialog) })
	issue2530WaitFor(t, 30*time.Second, "the dialog to take the approval", func() bool {
		approve := exec.Command("tmux", "send-keys", "-t", child.tmux, "1")
		approve.Env = e.env
		if out, err := approve.CombinedOutput(); err != nil {
			t.Fatalf("approve: %v %s", err, out)
		}
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if !strings.Contains(e.paneOf(child), dialog) {
				return true
			}
			time.Sleep(200 * time.Millisecond)
		}
		return false
	})
	var got []map[string]any
	issue2530WaitFor(t, 90*time.Second, "the end_turn reply", func() bool {
		e.pass()
		got = e.replies(sender, child)
		return e.model.finalsSent(part) == 1 && len(got) == 1 && recordText(got[0]) == e.model.final(part)
	})
	r := got[0]
	if r["turn_text_interim"] == true || r["supersedes_turn"] != first[0]["turn_uuid"] || r["from_id"] != sender.id {
		t.Fatalf("the end_turn reply must replace the pending mid-turn one: %v", r)
	}
}
