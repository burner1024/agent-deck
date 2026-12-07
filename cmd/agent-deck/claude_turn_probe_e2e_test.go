package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestClaudeTurnFactsProbe settles, against the real Claude Code CLI and a
// fake model server, three facts the reply record's design rests on. It
// logs what it sees and fails only when the facts it reads are missing:
//
//	P1: is the prompt's transcript record written before or after the
//	    UserPromptSubmit hook runs?
//	P2: does a Stop that a hook blocks write system/turn_duration (and a
//	    stop_hook_summary with preventedContinuation)?
//	P3: does a Stop (or StopFailure) fire after an API error?
//
// The Claude binary comes from AGENTDECK_E2E_CLAUDE_BIN (the relay-e2e
// workflow installs the pinned Claude Code); without it the test skips.
func TestClaudeTurnFactsProbe(t *testing.T) {
	claude := os.Getenv("AGENTDECK_E2E_CLAUDE_BIN")
	if claude == "" {
		t.Skip("set AGENTDECK_E2E_CLAUDE_BIN to a Claude Code binary (the relay-e2e workflow does)")
	}
	for _, tool := range []string{"tmux", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("requires %s", tool)
		}
	}
	p := newClaudeProbe(t, claude)
	defer p.report() // the log is the probe's answer, failed wait or not

	// P1 and a plain turn: the hook line records whether the transcript
	// already named the prompt's marker when UserPromptSubmit ran.
	p.prompt("PROBE-P1 say hello")
	p.waitEvent("Stop", 1)
	// P2: the probe hook blocks the first Stop of this turn once.
	p.prompt("PROBE-BLOCK say hello again")
	p.waitEvent("Stop", 3)
	// P3: the fake model answers this prompt with an API error.
	p.prompt("PROBE-ERR fail please")
	p.waitPane("the API error", func(s string) bool { return strings.Contains(s, "PROBE-ERR rejected") })
	// Any hook the error fires lands within this; there is no event to poll
	// for when the answer is that none fires.
	time.Sleep(5 * time.Second)
}

// probeMarkers finds the probe's prompt markers in a request body.
var probeMarkers = regexp.MustCompile(`PROBE-(P1|BLOCK|ERR|FEEDBACK)`)

type claudeProbe struct {
	t          *testing.T
	root, log  string
	transcript string
	env        []string
	model      *httptest.Server
	mu         sync.Mutex
	requests   int
	seen       []string // one line per model request: path and the body's PROBE- markers
}

func newClaudeProbe(t *testing.T, claude string) *claudeProbe {
	t.Helper()
	root, err := os.MkdirTemp("", "adprobe-") // short: the tmux socket path
	if err != nil {
		t.Fatal(err)
	}
	p := &claudeProbe{t: t, root: root, log: filepath.Join(root, "hooks.log")}
	p.model = httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(p.model.Close)
	home, proj := filepath.Join(root, "home"), filepath.Join(root, "proj")
	for _, d := range []string{filepath.Join(home, ".claude"), proj, filepath.Join(root, "tmux")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	hook, err := filepath.Abs(filepath.Join("testdata", "claude_turn_probe_hook.sh"))
	if err != nil {
		t.Fatal(err)
	}
	entry := []map[string]any{{"hooks": []map[string]any{{"type": "command", "command": hook}}}}
	hooks := map[string]any{}
	for _, ev := range []string{"UserPromptSubmit", "Stop", "StopFailure", "SessionEnd", "Notification", "PermissionRequest"} {
		hooks[ev] = entry
	}
	settings, _ := json.Marshal(map[string]any{"hooks": hooks, "permissions": map[string]any{"defaultMode": "default"}})
	writeFile(t, filepath.Join(home, ".claude", "settings.json"), string(settings), 0o600)
	state, _ := json.Marshal(map[string]any{
		"hasCompletedOnboarding": true, "bypassPermissionsModeAccepted": true,
		"customApiKeyResponses": map[string]any{"approved": []string{"e2e-dummy-key"}, "rejected": []string{}},
		"projects":              map[string]any{proj: map[string]any{"hasTrustDialogAccepted": true, "hasCompletedProjectOnboarding": true}},
	})
	writeFile(t, filepath.Join(home, ".claude.json"), string(state), 0o600)
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "TMUX") || strings.HasPrefix(name, "AGENTDECK_") || strings.HasPrefix(name, "XDG_") ||
			strings.HasPrefix(name, "ANTHROPIC_") || strings.HasPrefix(name, "CLAUDE") || name == "HOME" {
			continue
		}
		p.env = append(p.env, kv)
	}
	p.env = append(p.env, "HOME="+home, "TMUX_TMPDIR="+filepath.Join(root, "tmux"), "PROBE_LOG="+p.log,
		"ANTHROPIC_BASE_URL="+p.model.URL, "ANTHROPIC_API_KEY=e2e-dummy-key",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "DISABLE_AUTOUPDATER=1", "TERM=xterm-256color")
	t.Cleanup(func() {
		_ = p.tmux("kill-server")
		_ = os.RemoveAll(root)
	})
	if err := p.tmux("new-session", "-d", "-s", "probe", "-x", "200", "-y", "50", "-c", proj, claude); err != nil {
		t.Fatalf("start claude: %v", err)
	}
	p.waitPane("the Claude prompt", func(s string) bool { return strings.Contains(s, "❯") })
	return p
}

func (p *claudeProbe) tmux(args ...string) error {
	cmd := exec.Command("tmux", args...)
	cmd.Env = p.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("tmux %s: %w: %s", strings.Join(args, " "), err, out)
	}
	return nil
}

func (p *claudeProbe) pane() string {
	cmd := exec.Command("tmux", "capture-pane", "-p", "-t", "probe")
	cmd.Env = p.env
	out, _ := cmd.Output()
	return string(out)
}

func (p *claudeProbe) waitPane(what string, ok func(string) bool) {
	p.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for !ok(p.pane()) {
		if time.Now().After(deadline) {
			p.t.Fatalf("pane never showed %s:\n%s", what, p.pane())
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (p *claudeProbe) prompt(text string) {
	p.t.Helper()
	if err := p.tmux("send-keys", "-t", "probe", "-l", text); err != nil {
		p.t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if err := p.tmux("send-keys", "-t", "probe", "Enter"); err != nil {
		p.t.Fatal(err)
	}
}

// events returns the hook log's lines.
func (p *claudeProbe) events() []string {
	b, _ := os.ReadFile(p.log)
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func (p *claudeProbe) waitEvent(event string, n int) {
	p.t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for {
		count := 0
		for _, l := range p.events() {
			if strings.HasPrefix(l, event+" ") {
				count++
			}
		}
		if count >= n {
			return
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("saw %d %s events, want %d; pane:\n%s\nhooks:\n%s", count, event, n, p.pane(), strings.Join(p.events(), "\n"))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// serve is the fake Messages API: an API error for PROBE-ERR, else a short
// text reply.
func (p *claudeProbe) serve(w http.ResponseWriter, r *http.Request) {
	if strings.Contains(r.URL.Path, "count_tokens") {
		_, _ = fmt.Fprint(w, `{"input_tokens":100}`)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	p.mu.Lock()
	p.seen = append(p.seen, fmt.Sprintf("%s %s markers=%q", r.Method, r.URL.Path, probeMarkers.FindAllString(string(body), -1)))
	p.mu.Unlock()
	var q struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &q); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	// The newest user turn decides: earlier turns stay in the history.
	last := ""
	for i := len(q.Messages) - 1; i >= 0; i-- {
		if c := string(q.Messages[i].Content); q.Messages[i].Role == "user" && probeMarkers.MatchString(c) {
			last = c
			break
		}
	}
	if strings.Contains(last, "PROBE-ERR") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprint(w, `{"type":"error","error":{"type":"invalid_request_error","message":"PROBE-ERR rejected"}}`)
		return
	}
	p.mu.Lock()
	p.requests++
	n := p.requests
	p.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	emit := func(event string, data any) {
		b, _ := json.Marshal(data)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
		if flusher != nil {
			flusher.Flush()
		}
	}
	emit("message_start", map[string]any{"type": "message_start", "message": map[string]any{
		"id": fmt.Sprintf("msg_%d", time.Now().UnixNano()), "type": "message", "role": "assistant", "model": q.Model,
		"content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": map[string]int{"input_tokens": 100, "output_tokens": 0}}})
	emit("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
	emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": fmt.Sprintf("PROBE-REPLY %d", n)}})
	emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
	emit("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil}, "usage": map[string]int{"output_tokens": 5}})
	emit("message_stop", map[string]any{"type": "message_stop"})
}

// report logs the hook lines and a digest of every transcript record (type,
// subtype, flags, text head), then the answers it can read off them.
func (p *claudeProbe) report() {
	p.t.Helper()
	events := p.events()
	p.mu.Lock()
	p.t.Logf("model requests:\n%s", strings.Join(p.seen, "\n"))
	p.mu.Unlock()
	p.t.Logf("hook events:\n%s", strings.Join(events, "\n"))
	for _, l := range events {
		if i := strings.Index(l, `"transcript_path":"`); i >= 0 {
			rest := l[i+len(`"transcript_path":"`):]
			p.transcript = rest[:strings.Index(rest, `"`)]
			break
		}
	}
	// Errorf, not Fatal: report runs deferred, possibly after a Fatal.
	if p.transcript == "" {
		p.t.Errorf("no hook payload named the transcript")
		return
	}
	f, err := os.Open(p.transcript)
	if err != nil {
		p.t.Errorf("open transcript: %v", err)
		return
	}
	defer f.Close()
	var digest []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	offset := 0
	for sc.Scan() {
		line := sc.Bytes()
		var rec map[string]any
		_ = json.Unmarshal(line, &rec)
		head := string(line)
		if len(head) > 400 {
			head = head[:400]
		}
		digest = append(digest, fmt.Sprintf("@%d type=%v subtype=%v isMeta=%v isApiErrorMessage=%v | %s",
			offset, rec["type"], rec["subtype"], rec["isMeta"], rec["isApiErrorMessage"], head))
		offset += len(line) + 1
	}
	if err := sc.Err(); err != nil {
		p.t.Errorf("read transcript: %v", err)
	}
	p.t.Logf("transcript %s:\n%s", p.transcript, strings.Join(digest, "\n"))
}
