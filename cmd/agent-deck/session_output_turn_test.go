package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/asheshgoplani/agent-deck/internal/session"
)

// An inbox record cut to its size cap names `session output <id> --turn
// <turn_uuid>`. Once the child has taken a newer turn, plain `session output`
// prints that newer turn; --turn still prints the cut one, whole.
func TestSessionOutputTurnReadsAnEarlierTurn(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess CLI test skipped in short mode")
	}
	home := t.TempDir()
	project := filepath.Join(home, "proj")
	id := sessionMoveAddSession(t, home, project, "worker")
	const claudeID = "dddddddd-dddd-dddd-dddd-dddddddddddd"
	if stdout, stderr, code := runAgentDeck(t, home, "session", "set", id, "claude-session-id", claudeID); code != 0 {
		t.Fatalf("set claude-session-id (exit %d)\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	resolved := project
	if r, err := filepath.EvalSymlinks(project); err == nil {
		resolved = r
	}
	projectsDir := filepath.Join(home, ".claude", "projects", session.ConvertToClaudeDirName(resolved))
	if err := os.MkdirAll(projectsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const cutUUID = "0b6e7c1a-2f4d-4c8e-9a13-5d7f2e8b4c60"
	long := strings.TrimSpace(strings.Repeat("the cut reply ", 200))
	record := func(typ, uuid, ts string, content any) string {
		b, err := json.Marshal(map[string]any{"type": typ, "uuid": uuid, "sessionId": claudeID, "timestamp": ts,
			"message": map[string]any{"role": typ, "content": content}})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	text := func(s string) []map[string]string { return []map[string]string{{"type": "text", "text": s}} }
	lines := []string{
		record("user", "u0", "2026-12-24T10:00:00Z", "report"),
		record("assistant", cutUUID, "2026-12-24T10:01:00Z", text(long)),
		record("user", "u1", "2026-12-24T10:02:00Z", "next"),
		record("assistant", "a1", "2026-12-24T10:03:00Z", text("A NEWER TURN")),
	}
	if err := os.WriteFile(filepath.Join(projectsDir, claudeID+".jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if last := issue2481OutputJSON(t, home, id, "--json"); last["content"] != "A NEWER TURN" {
		t.Fatalf("last response = %v, want the newer turn", last["content"])
	}
	turn := issue2481OutputJSON(t, home, id, "--json", "--turn", cutUUID)
	if turn["content"] != long || turn["timestamp"] != "2026-12-24T10:01:00Z" || turn["claude_session_id"] != claudeID {
		t.Fatalf("--turn read = %v, want the cut turn's whole text", turn)
	}
	if _, ok := turn["content_version"]; ok {
		t.Fatalf("a --turn read carries no content_version: %v", turn)
	}
	stdout, stderr, code := runAgentDeck(t, home, "session", "output", id, "-q", "--turn", cutUUID)
	if code != 0 || stdout != long+"\n" {
		t.Fatalf("-q --turn: exit %d\nstdout: %q\nstderr: %s", code, stdout, stderr)
	}

	stdout, stderr, code = runAgentDeck(t, home, "session", "output", id, "--json", "--turn", "missing-uuid")
	if code != 2 || !strings.Contains(stdout, "turn not found: missing-uuid is not in transcript") {
		t.Fatalf("unknown turn: exit %d, want 2\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	stdout, stderr, code = runAgentDeck(t, home, "session", "output", id, "--json", "--pane", "--turn", cutUUID)
	if code != 1 || !strings.Contains(stdout, "--turn cannot be combined with --pane or --if-version") {
		t.Fatalf("--turn with --pane: exit %d, want 1\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
}
