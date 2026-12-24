package session

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A record cut to the size cap names its turn by uuid. The read of that uuid
// returns the turn's whole text after the child has taken a newer turn, and
// the same text the record's turn facts took, so text_full_bytes matches it.
func TestReadTranscriptTurn(t *testing.T) {
	long := strings.Repeat("the full reply ", 200)
	lines := []string{
		fxHuman("u0", "report"),
		fxAssistantToolUse("a0-tool"),
		fxToolResult("u0-result"),
		fxAssistantText("a0", long),
		fxHuman("u1", "next"),
		fxAssistantText("a1", "a newer turn"),
	}
	path := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cutTurn := classifyTranscriptTail(lines[:4])
	if cutTurn.UUID != "a0" {
		t.Fatalf("fixture: the first turn's facts name %q, want a0", cutTurn.UUID)
	}

	got, err := readTranscriptTurn(path, "a0", "sid")
	if err != nil {
		t.Fatalf("read a0: %v", err)
	}
	want := ResponseOutput{Tool: "claude", Role: "assistant", Content: cutTurn.Text, SessionID: "sid", AssistantUUID: "a0"}
	if *got != want {
		t.Fatalf("read a0 = %+v, want %+v", *got, want)
	}
	if len(got.Content) != len(strings.TrimSpace(long)) {
		t.Fatalf("read a0 holds %d bytes, want the whole %d", len(got.Content), len(strings.TrimSpace(long)))
	}

	if newer, err := readTranscriptTurn(path, "a1", "sid"); err != nil || newer.Content != "a newer turn" {
		t.Fatalf("read a1 = %+v, %v", newer, err)
	}
	for _, tc := range []struct {
		uuid, want string
		notFound   bool
	}{
		{"u1", "turn u1 is a user record, not an assistant reply", false},
		{"a0-tool", "turn a0-tool holds no text", false},
		{"gone", "turn not found: gone is not in transcript " + path + " (a /clear starts a new transcript)", true},
	} {
		_, err := readTranscriptTurn(path, tc.uuid, "sid")
		if err == nil || err.Error() != tc.want || errors.Is(err, ErrTurnNotFound) != tc.notFound {
			t.Fatalf("read %s: err = %v, want %q (not found: %v)", tc.uuid, err, tc.want, tc.notFound)
		}
	}
}

func TestGetTurnResponseNeedsClaudeTranscript(t *testing.T) {
	inst := &Instance{ID: "w1", Tool: "codex"}
	_, err := inst.GetTurnResponse(nil, "a0")
	if err == nil || err.Error() != "reading a turn by uuid needs a Claude transcript; session w1 runs codex" {
		t.Fatalf("codex session: err = %v", err)
	}
	if _, err := (&Instance{ID: "w2", Tool: "claude"}).GetTurnResponse(nil, " "); err == nil || err.Error() != "empty turn uuid" {
		t.Fatalf("blank uuid: err = %v", err)
	}
}
