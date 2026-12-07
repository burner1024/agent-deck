package main

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// End-to-end tests of the reply relay with the real Claude Code CLI against a
// fake model server. A sibling sends a hooked Claude child a task; the notify
// daemon's turn consumer must give the sender exactly the turn's end: the
// final text after a permission prompt, the continuation's text after a Stop
// another hook blocked, a closing record after Esc and after the Claude
// process is killed.
//
// The Claude binary comes from AGENTDECK_E2E_CLAUDE_BIN (the relay-e2e
// workflow installs the pinned Claude Code); without it the tests skip.

const relayE2EProfile = "e2erelay"

var relayPartRE = regexp.MustCompile(`PART-[A-Z]+|PROBE-BLOCK`)

// relayModel is the fake Anthropic Messages API. The newest user message that
// names a part picks the script:
//   - PART-PERM, PART-SLOW: interim text and one Bash call, then the final
//     text once the tool result comes back;
//   - PROBE-BLOCK: a first answer, then (after the blocking hook's feedback)
//     the continuation's answer;
//   - anything else: "ok".
type relayModel struct {
	srv     *httptest.Server
	mu      sync.Mutex
	command map[string]string // part -> Bash command
	finals  map[string]int    // part -> final replies sent
}

func newRelayModel(t *testing.T) *relayModel {
	t.Helper()
	m := &relayModel{command: map[string]string{}, finals: map[string]int{}}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *relayModel) final(part string) string { return part + " FINAL the release branch is pushed." }
func (m *relayModel) interim(part string) string {
	return part + " INTERIM gate green. A live run here, then the commit:"
}

const (
	relayBlockFirst = "PROBE-BLOCK first answer"
	relayBlockFinal = "PROBE-BLOCK continuation done"
)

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
	body, err := io.ReadAll(r.Body)
	if err == nil {
		err = json.Unmarshal(body, &q)
	}
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	// Claude Code passes a blocking Stop hook's reason to the model as a
	// system message, not in the last user message.
	part, toolResult, feedback := "", false, strings.Contains(string(body), "PROBE-FEEDBACK")
	for i := len(q.Messages) - 1; i >= 0 && part == ""; i-- {
		if q.Messages[i].Role == "user" {
			part = relayPartRE.FindString(string(q.Messages[i].Content))
		}
	}
	if n := len(q.Messages); n > 0 && q.Messages[n-1].Role == "user" {
		last := string(q.Messages[n-1].Content)
		toolResult = strings.Contains(last, "tool_result")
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
	m.mu.Lock()
	command := m.command[part]
	m.mu.Unlock()
	switch {
	case part == "PROBE-BLOCK" && feedback:
		text(0, relayBlockFinal)
	case part == "PROBE-BLOCK":
		text(0, relayBlockFirst)
	case command == "" || len(q.Tools) == 0:
		text(0, "ok")
	case !toolResult:
		text(0, m.interim(part))
		input, _ := json.Marshal(map[string]any{"command": command, "description": "Live run", "timeout": 600000})
		emit("content_block_start", map[string]any{"type": "content_block_start", "index": 1, "content_block": map[string]any{
			"type": "tool_use", "id": fmt.Sprintf("toolu_%d", time.Now().UnixNano()), "name": "Bash", "input": map[string]any{}}})
		emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": 1, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(input)}})
		emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": 1})
		reason = "tool_use"
	default:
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
// pane, the sender's inbox and every log, transcript, spool and state file
// under the test root.
func (e *relayEnv) diagnoseOnFailure(sender, child relaySession) {
	e.t.Cleanup(func() {
		if !e.t.Failed() {
			return
		}
		e.t.Logf("pane of %s:\n%s", child.id, e.paneOf(child))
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

// project makes a trusted project directory. allowBash lets the child run
// Bash without a permission prompt; blockHook adds a Stop hook that blocks a
// PROBE-BLOCK turn's first Stop, as another tool's hook would.
func (e *relayEnv) project(name string, allowBash, blockHook bool) string {
	e.t.Helper()
	dir := filepath.Join(e.root, "proj", name)
	if err := os.MkdirAll(filepath.Join(dir, ".claude"), 0o700); err != nil {
		e.t.Fatal(err)
	}
	// Claude Code defaults to auto mode, which decides permission prompts
	// itself: pin the mode that asks.
	settings := map[string]any{"permissions": map[string]any{"defaultMode": "default"}}
	if allowBash {
		settings["permissions"] = map[string]any{"defaultMode": "default", "allow": []string{"Bash"}}
	}
	if blockHook {
		hook, err := filepath.Abs(filepath.Join("testdata", "claude_turn_probe_hook.sh"))
		if err != nil {
			e.t.Fatal(err)
		}
		command := "PROBE_LOG=" + filepath.Join(e.root, "block-hook.log") + " sh " + hook
		settings["hooks"] = map[string]any{"Stop": []map[string]any{{"hooks": []map[string]any{{"type": "command", "command": command}}}}}
	}
	b, _ := json.Marshal(settings)
	writeFile(e.t, filepath.Join(dir, ".claude", "settings.json"), string(b), 0o600)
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
	b, _ = json.Marshal(state)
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
	return e.add("sender", "claude", e.project("sender", false, false), false)
}

func (e *relayEnv) paneOf(s relaySession) string {
	capture := exec.Command("tmux", "capture-pane", "-p", "-t", s.tmux)
	capture.Env = e.env
	out, _ := capture.Output()
	return string(out)
}

func (e *relayEnv) keys(s relaySession, keys ...string) {
	e.t.Helper()
	cmd := exec.Command("tmux", append([]string{"send-keys", "-t", s.tmux}, keys...)...)
	cmd.Env = e.env
	if out, err := cmd.CombinedOutput(); err != nil {
		e.t.Fatalf("send-keys %v: %v %s", keys, err, out)
	}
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

// send sends the child a message from the sender, as `session send` from
// inside the sender's session does.
func (e *relayEnv) send(sender, child relaySession, text string) {
	e.t.Helper()
	e.waitPaneOf(child, "the Claude prompt", 60*time.Second, func(p string) bool { return strings.Contains(p, "❯") })
	e.cliRelayEnv([]string{"AGENTDECK_INSTANCE_ID=" + sender.id}, "session", "send", "--no-wait", child.id, text)
}

// pass runs one notify-daemon pass.
func (e *relayEnv) pass() { e.cliRelay("notify-daemon", "--once") }

// replies is the sender's pending inbox narrowed to child.
func (e *relayEnv) replies(sender, child relaySession) []map[string]any {
	e.t.Helper()
	return childRecords(e.t, e.cliRelay("inbox", "peek", sender.id, "--json"), child.id)
}

// waitReplies runs daemon passes until ok accepts the sender's records.
func (e *relayEnv) waitReplies(sender, child relaySession, what string, timeout time.Duration, ok func([]map[string]any) bool) []map[string]any {
	e.t.Helper()
	var got []map[string]any
	issue2530WaitFor(e.t, timeout, what, func() bool {
		e.pass()
		got = e.replies(sender, child)
		return ok(got)
	})
	return got
}

func relayReplies(recs []map[string]any) []map[string]any {
	var out []map[string]any
	for _, r := range recs {
		if n, _ := r["note"].(string); n == "" {
			out = append(out, r)
		}
	}
	return out
}

func relayNotes(recs []map[string]any, kind string) []map[string]any {
	var out []map[string]any
	for _, r := range recs {
		if r["note"] == kind {
			out = append(out, r)
		}
	}
	return out
}

// claudePID is the pane's interactive Claude process, from Claude Code's own
// session records.
func (e *relayEnv) claudePID(child relaySession) int {
	e.t.Helper()
	var pid int
	issue2530WaitFor(e.t, 30*time.Second, "the Claude session record", func() bool {
		matches, _ := filepath.Glob(filepath.Join(e.root, "home", ".claude", "sessions", "*.json"))
		for _, m := range matches {
			b, err := os.ReadFile(m)
			if err != nil {
				continue
			}
			var rec struct {
				PID  int    `json:"pid"`
				Kind string `json:"kind"`
			}
			if json.Unmarshal(b, &rec) == nil && rec.PID > 0 && rec.Kind != "bg" {
				pid = rec.PID
				return true
			}
		}
		return false
	})
	return pid
}

// A permission prompt mid-turn: the sender gets one attention note, then the
// final text once, never the interim text as a reply.
func TestRelayTurnEndE2E_PermissionPromptThenFinal(t *testing.T) {
	e := newRelayEnv(t)
	part := "PART-PERM"
	// A command that writes: Claude asks before it.
	e.model.setCommand(part, "touch approved-run")
	sender := e.addSender()
	child := e.add("worker", "claude", e.project("child", false, false), true)
	e.diagnoseOnFailure(sender, child)
	e.pass()
	e.send(sender, child, part+": land the release branch")

	const dialog = "Do you want to proceed?"
	e.waitPaneOf(child, "the permission dialog", 60*time.Second, func(p string) bool { return strings.Contains(p, dialog) })
	first := e.waitReplies(sender, child, "the attention note", 30*time.Second, func(r []map[string]any) bool {
		return len(relayNotes(r, "attention")) == 1
	})
	if replies := relayReplies(first); len(replies) != 0 {
		t.Fatalf("a reply before the turn ended: %v", replies)
	}
	if n := relayNotes(first, "attention")[0]; n["tier"] != "info" || !strings.HasPrefix(recordText(n), "waiting on a permission prompt: Bash") {
		t.Fatalf("attention note = %v", n)
	}
	issue2530WaitFor(t, 30*time.Second, "the dialog to take the approval", func() bool {
		e.keys(child, "1")
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if !strings.Contains(e.paneOf(child), dialog) {
				return true
			}
			time.Sleep(200 * time.Millisecond)
		}
		return false
	})
	got := e.waitReplies(sender, child, "the final reply", 90*time.Second, func(r []map[string]any) bool {
		return e.model.finalsSent(part) == 1 && len(relayReplies(r)) == 1
	})
	r := relayReplies(got)[0]
	if recordText(r) != e.model.final(part) || r["from_id"] != sender.id || r["prompt_key"] == nil {
		t.Fatalf("the reply must be the final text, keyed by prompt: %v", r)
	}
	for i := 0; i < 3; i++ {
		e.pass()
	}
	if again := relayReplies(e.replies(sender, child)); len(again) != 1 {
		t.Fatalf("the turn was recorded %d times", len(again))
	}
}

// Another hook blocks the first Stop: the turn goes on, and the sender gets
// the continuation's text only, once.
func TestRelayTurnEndE2E_ForeignBlockedStop(t *testing.T) {
	e := newRelayEnv(t)
	sender := e.addSender()
	child := e.add("worker", "claude", e.project("child", true, true), true)
	e.diagnoseOnFailure(sender, child)
	e.pass()
	e.send(sender, child, "PROBE-BLOCK say hello")
	got := e.waitReplies(sender, child, "the continuation's reply", 90*time.Second, func(r []map[string]any) bool {
		return len(relayReplies(r)) > 0
	})
	for i := 0; i < 3; i++ {
		e.pass()
	}
	got = relayReplies(e.replies(sender, child))
	if len(got) != 1 || recordText(got[0]) != relayBlockFinal || !strings.HasSuffix(fmt.Sprint(got[0]["prompt_key"]), "#1") {
		t.Fatalf("replies = %v, want one with %q under the first continuation's key", got, relayBlockFinal)
	}
	if _, err := os.Stat(filepath.Join(e.root, "block-hook.log.blocked")); err != nil {
		t.Fatalf("the foreign hook never blocked: %v", err)
	}
}

// Esc mid-turn, then a new message: the interrupted turn is closed for its
// sender (it carries the last text), and the new turn is answered.
func TestRelayTurnEndE2E_EscThenNextPrompt(t *testing.T) {
	e := newRelayEnv(t)
	part := "PART-SLOW"
	e.model.setCommand(part, "timeout 300 tail -f /dev/null")
	sender := e.addSender()
	child := e.add("worker", "claude", e.project("child", true, false), true)
	e.diagnoseOnFailure(sender, child)
	e.pass()
	e.send(sender, child, part+": land the release branch")
	e.waitPaneOf(child, "the interim text", 60*time.Second, func(p string) bool { return strings.Contains(p, "INTERIM") })
	time.Sleep(2 * time.Second) // let the Bash call start (Claude Code refuses a bare long sleep)
	e.keys(child, "Escape")
	e.waitPaneOf(child, "the interrupt", 30*time.Second, func(p string) bool { return strings.Contains(strings.ToLower(p), "interrupted") })
	e.pass()
	e.send(sender, child, "PART-NEXT say ok")
	got := e.waitReplies(sender, child, "both turns' records", 90*time.Second, func(r []map[string]any) bool {
		return len(relayReplies(r)) >= 2
	})
	replies := relayReplies(got)
	if len(replies) != 2 || !strings.Contains(recordText(replies[0]), "INTERIM") || recordText(replies[1]) != "ok" {
		t.Fatalf("replies = %v, want the interrupted turn's close (last text) then ok", replies)
	}
}

// kill -9 of Claude mid-turn: the sender gets a closing record.
func TestRelayTurnEndE2E_ClaudeKilledMidTurn(t *testing.T) {
	e := newRelayEnv(t)
	part := "PART-SLOW"
	e.model.setCommand(part, "timeout 300 tail -f /dev/null")
	sender := e.addSender()
	child := e.add("worker", "claude", e.project("child", true, false), true)
	e.diagnoseOnFailure(sender, child)
	e.pass()
	e.send(sender, child, part+": land the release branch")
	e.waitPaneOf(child, "the interim text", 60*time.Second, func(p string) bool { return strings.Contains(p, "INTERIM") })
	e.pass()
	pid := e.claudePID(child)
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill %d: %v", pid, err)
	}
	got := e.waitReplies(sender, child, "the closing record", 60*time.Second, func(r []map[string]any) bool {
		return len(relayReplies(r)) > 0
	})
	r := relayReplies(got)[0]
	if !strings.HasPrefix(recordText(r), "the Claude process ended mid-turn") || !strings.Contains(recordText(r), "INTERIM") {
		t.Fatalf("closing record = %v (pid %s)", r, strconv.Itoa(pid))
	}
}
