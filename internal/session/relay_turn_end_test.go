package session

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/tmux"
)

// A reply to a send is the turn's end. A Claude child read as waiting
// mid-turn (a two-minute tool call outlived the hook fast path) wrote its
// interim text to the sender as the reply, and the real end_turn text,
// whose prompt lay beyond the 512 KB transcript tail, reached nobody.

// writeHookEventForTest writes the child's hook status file as the hook
// handler would after event, received at at.
func writeHookEventForTest(t *testing.T, instanceID, status, event string, at time.Time) {
	t.Helper()
	path := hookStatusFilePath(instanceID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	data := fmt.Sprintf(`{"status":%q,"event":%q,"ts":%d}`, status, event, at.Unix())
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

// fxBigToolResult is a tool result carrying n bytes of output (a gate log).
func fxBigToolResult(uuid string, n int) string {
	rec := map[string]any{
		"type": "user", "uuid": uuid, "isSidechain": false,
		"message": map[string]any{"role": "user", "content": []map[string]any{{"type": "tool_result", "tool_use_id": "t1", "content": strings.Repeat("x", n)}}},
	}
	b, _ := json.Marshal(rec)
	return string(b)
}

func TestHoldInterimTurn(t *testing.T) {
	now := time.Date(2026, 12, 7, 9, 57, 47, 0, time.UTC)
	text := now.Add(-2*time.Minute - 25*time.Second) // the interim text, before a 2-minute tool call
	claude := &Instance{ID: "c", Tool: "claude"}
	interim := TurnFacts{UUID: "x", FinalTextPending: true, At: text}
	hook := func(status, event string, at time.Time) *HookStatus {
		return &HookStatus{Status: status, Event: event, UpdatedAt: at}
	}
	cases := []struct {
		name  string
		inst  *Instance
		facts TurnFacts
		hs    *HookStatus
		to    string
		want  bool
	}{
		{"stale running hook mid tool call", claude, interim, hook("running", "PreToolUse", text.Add(10*time.Second)), "waiting", true},
		{"no hook file", claude, interim, nil, "waiting", true},
		{"previous turn's Stop only", claude, interim, hook("waiting", "Stop", text.Add(-time.Minute)), "waiting", true},
		{"Stop after the text", claude, interim, hook("waiting", "Stop", now), "waiting", false},
		{"Stop in the text's second", claude, interim, hook("waiting", "Stop", text.Truncate(time.Second)), "waiting", false},
		{"permission prompt after the text", claude, interim, hook("waiting", "PermissionRequest", text.Add(time.Second)), "waiting", false},
		{"process exited after the text", claude, interim, hook("dead", "SessionEnd", now), "waiting", false},
		{"error status", claude, interim, hook("running", "PreToolUse", text), "error", false},
		{"final text", claude, TurnFacts{UUID: "y", At: text}, hook("running", "PreToolUse", text), "waiting", false},
		{"past the hold bound", claude, TurnFacts{UUID: "x", FinalTextPending: true, At: now.Add(-interimHoldMax)}, hook("running", "PreToolUse", text), "waiting", false},
		{"no record time, running hook", claude, TurnFacts{UUID: "x", FinalTextPending: true}, hook("running", "PreToolUse", text), "waiting", true},
		{"no record time, no hook", claude, TurnFacts{UUID: "x", FinalTextPending: true}, nil, "waiting", false},
		{"not a Claude transcript", &Instance{ID: "c", Tool: "codex"}, interim, hook("running", "PreToolUse", text), "waiting", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := holdInterimTurn(tc.inst, tc.facts, tc.hs, tc.to, now); got != tc.want {
				t.Fatalf("holdInterimTurn = %v, want %v", got, tc.want)
			}
		})
	}
}

// The incident end to end through the daemon's poll path: a sibling's send,
// interim text, a tool call, the pane read as waiting with a stale running
// hook, then the end_turn text and Stop.
func TestRelayTurnEnd_MidTurnFlipMakesNoReplyAndTheEndTurnDoes(t *testing.T) {
	f := newPR5Fixture(t)
	sib := pr5Sibling(f.child.ProjectPath)
	f.saveRegistry(t, sib)
	start := time.Now().Add(-3 * time.Minute)
	f.appendTurn(t, fxHuman("u0", SendEnvelope(sib.ID)+"\nland the release branch"),
		fxAssistantTextAt("uuid-interim", "Gate green. A live run of the hook here, then the commit:", start),
		fxAssistantToolUse("uuid-tool"), fxToolResult("uuid-result"))
	writeHookEventForTest(t, f.child.ID, "running", "PreToolUse", start.Add(time.Second))
	waiting := map[string]string{f.child.ID: "waiting", f.parent.ID: "waiting", sib.ID: "idle"}

	f.d.recordTerminalTurns("default", f.byID, waiting, nil)
	if got := readSenderRecords(t, sib.ID); len(got) != 0 {
		t.Fatalf("a mid-turn flip made a reply: %+v", got)
	}
	if got := childRecords(t, f); len(got) != 0 {
		t.Fatalf("a mid-turn flip made a parent record: %+v", got)
	}
	if e := LastTurnJournalEntry(f.child.ID); e != nil {
		t.Fatalf("a held turn was journaled: %+v", e)
	}

	final := "The release branch is pushed."
	f.appendTurn(t, fxAssistantTextAt("uuid-final", final, time.Now()))
	writeHookEventForTest(t, f.child.ID, "waiting", "Stop", time.Now())
	f.d.recordTerminalTurns("default", f.byID, waiting, nil)

	replies := readSenderRecords(t, sib.ID)
	if len(replies) != 1 {
		t.Fatalf("want exactly the end_turn reply, got %d: %+v", len(replies), replies)
	}
	r := replies[0]
	if r.TargetKind != InboxTargetKindReply || r.Text != final || r.TurnUUID != "uuid-final" || r.TurnTextInterim ||
		r.Trigger != TurnTriggerSend || r.FromID != sib.ID {
		t.Fatalf("reply record: %+v", r)
	}
}

// A record already made mid-turn (a permission prompt is a real stop) is
// followed by the end_turn record, which replaces it while still pending.
func TestRelayTurnEnd_EndTurnSupersedesPendingInterimReply(t *testing.T) {
	f := newPR5Fixture(t)
	sib := pr5Sibling(f.child.ProjectPath)
	f.saveRegistry(t, sib)
	start := time.Now().Add(-time.Minute)
	f.appendTurn(t, fxHuman("u0", SendEnvelope(sib.ID)+"\ndeploy it"),
		fxAssistantTextAt("uuid-interim", "Deploying now:", start), fxAssistantToolUse("uuid-tool"))
	writeHookEventForTest(t, f.child.ID, "waiting", "PermissionRequest", start.Add(time.Second))
	waiting := map[string]string{f.child.ID: "waiting", f.parent.ID: "waiting", sib.ID: "idle"}
	f.d.recordTerminalTurns("default", f.byID, waiting, nil)

	first := readSenderRecords(t, sib.ID)
	if len(first) != 1 || !first[0].TurnTextInterim || first[0].TurnUUID != "uuid-interim" {
		t.Fatalf("a permission prompt reports the open turn, marked interim: %+v", first)
	}

	f.appendTurn(t, fxToolResult("uuid-result"), fxAssistantTextAt("uuid-final", "Deployed.", time.Now()))
	writeHookEventForTest(t, f.child.ID, "waiting", "Stop", time.Now())
	f.d.recordTerminalTurns("default", f.byID, waiting, nil)

	replies := readSenderRecords(t, sib.ID)
	if len(replies) != 1 {
		t.Fatalf("the end_turn record must replace the pending interim one, got %d: %+v", len(replies), replies)
	}
	if r := replies[0]; r.Text != "Deployed." || r.TurnTextInterim || r.SupersedesTurn != "uuid-interim" || r.FromID != sib.ID {
		t.Fatalf("reply record: %+v", r)
	}
	parent := childRecords(t, f)
	if len(parent) != 1 || parent[0].Text != "Deployed." || parent[0].SupersedesTurn != "uuid-interim" {
		t.Fatalf("parent copy must be replaced too: %+v", parent)
	}
}

// Once the interim record was drained, the end_turn record follows it as a
// new record that names what it supersedes.
func TestRelayTurnEnd_EndTurnFollowsDrainedInterimReply(t *testing.T) {
	f := newPR5Fixture(t)
	sib := pr5Sibling(f.child.ProjectPath)
	f.saveRegistry(t, sib)
	start := time.Now().Add(-time.Minute)
	f.appendTurn(t, fxHuman("u0", SendEnvelope(sib.ID)+"\ndeploy it"),
		fxAssistantTextAt("uuid-interim", "Deploying now:", start), fxAssistantToolUse("uuid-tool"))
	writeHookEventForTest(t, f.child.ID, "waiting", "PermissionRequest", start.Add(time.Second))
	waiting := map[string]string{f.child.ID: "waiting", f.parent.ID: "waiting", sib.ID: "idle"}
	f.d.recordTerminalTurns("default", f.byID, waiting, nil)
	if got, err := DrainInboxForParent(sib.ID); err != nil || len(got) != 1 {
		t.Fatalf("drain of the interim reply: %v %+v", err, got)
	}

	f.appendTurn(t, fxToolResult("uuid-result"), fxAssistantTextAt("uuid-final", "Deployed.", time.Now()))
	writeHookEventForTest(t, f.child.ID, "waiting", "Stop", time.Now())
	f.d.recordTerminalTurns("default", f.byID, waiting, nil)

	replies := readSenderRecords(t, sib.ID)
	if len(replies) != 1 || replies[0].Text != "Deployed." || replies[0].SupersedesTurn != "uuid-interim" {
		t.Fatalf("want the end_turn reply after the drained interim one: %+v", replies)
	}
}

// A turn longer than the tail window still names its prompt's sender.
func TestTurnFacts_PromptBeyondTailWindowKeepsSender(t *testing.T) {
	cases := []struct {
		name  string
		lines func() []string
	}{
		{"tool output past 512 KB", func() []string {
			return []string{fxBigToolResult("r-big", 600*1024)}
		}},
		{"more records than the line bound", func() []string {
			var out []string
			for i := 0; i < turnScanTailLines+50; i++ {
				out = append(out, fxAssistantToolUse(fmt.Sprintf("tu%d", i)), fxToolResult(fmt.Sprintf("tr%d", i)))
			}
			return out
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "t.jsonl")
			lines := []string{fxHuman("u0", SendEnvelope("sender-1")+"\nrun the gate"), fxAssistantText("a0", "Running it:"), fxAssistantToolUse("tu")}
			lines = append(lines, tc.lines()...)
			lines = append(lines, fxAssistantText("a-final", "The gate passed."))
			if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			cache := &turnFactsCache{entries: map[string]turnFactsCacheEntry{}}
			facts, err := cache.Facts(path)
			if err != nil {
				t.Fatal(err)
			}
			if facts.Trigger != TurnTriggerSend || facts.FromID != "sender-1" || facts.UUID != "a-final" || facts.FinalTextPending {
				t.Fatalf("facts = %+v", facts)
			}
			if bg, err := cache.Background(path); err != nil {
				t.Fatalf("background scan after the wide read: %v %+v", err, bg)
			}
		})
	}
}

func TestRecordGapNotes(t *testing.T) {
	base := TransitionNotificationEvent{ChildSessionID: "child-1", ChildTitle: "worker", ToStatus: "waiting",
		TargetKind: InboxTargetKindReply, Tier: TurnTierUrgent, Text: "Gate green. A live run here, then the commit:"}
	interim, cut := base, base
	interim.TurnTextInterim = true
	cut.Text, cut.TextCut, cut.TextFullBytes = "The layer is pushed…", true, 9000
	read := "read it with `agent-deck session output child-1`"

	if got := NudgeHeadline(base); !strings.HasSuffix(got, nudgeContextSuffix) {
		t.Fatalf("a whole record keeps the context suffix: %q", got)
	}
	for _, tc := range []struct {
		name string
		ev   TransitionNotificationEvent
		note string
	}{
		{"interim", interim, "mid-turn text, not the final reply; " + read},
		{"cut", cut, fmt.Sprintf("text cut to %d of 9000 bytes; %s", len(cut.Text), read)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			head := NudgeHeadline(tc.ev)
			if strings.Contains(head, "details are in this turn's context") || !strings.HasSuffix(head, " · "+tc.note) {
				t.Fatalf("headline = %q", head)
			}
			if body := FormatInboxRecords([]TransitionNotificationEvent{tc.ev}, "h"); !strings.Contains(body, "    ["+tc.note+"]\n") {
				t.Fatalf("record body = %q", body)
			}
			if h := drainContextHeader([]TransitionNotificationEvent{base, tc.ev}); !strings.Contains(h, "a record marked cut or mid-turn lacks the reply: read that child with `agent-deck session output <id>`") {
				t.Fatalf("drain header = %q", h)
			}
		})
	}
	if h := drainContextHeader([]TransitionNotificationEvent{base}); !strings.Contains(h, "do not re-read the child unless you need more") {
		t.Fatalf("whole records keep the no-re-read note: %q", h)
	}
	if body := FormatInboxRecords([]TransitionNotificationEvent{base}, "h"); strings.Contains(body, "    [") {
		t.Fatalf("a whole record carries no gap note: %q", body)
	}
}

// The cut a producer makes at [inbox] max_text_bytes is on the record.
func TestRelayTurnEnd_CutTextIsMarked(t *testing.T) {
	f := newPR5Fixture(t)
	inboxConfigOverride = &InboxConfig{MaxTextBytes: 64}
	long := strings.Repeat("word ", 40)
	f.appendTurn(t, fxHuman("u0", "report"), fxAssistantText("a0", long))
	f.d.recordTerminalTurns("default", f.byID, map[string]string{f.child.ID: "waiting", f.parent.ID: "waiting"}, nil)
	recs := childRecords(t, f)
	if len(recs) != 1 || !recs[0].TextCut || recs[0].TextFullBytes != len(strings.TrimSpace(long)) || len(recs[0].Text) > 64 {
		t.Fatalf("record = %+v", recs)
	}
	short := TransitionNotificationEvent{ChildSessionID: "c", Text: "whole"}
	if recordGapNote(short) != "" {
		t.Fatal("an uncut record has no gap note")
	}
}

func TestClaudeTurnStillRunning(t *testing.T) {
	sampled := time.Now()
	cases := []struct {
		name   string
		claude bool
		hook   string
		st     Status
		sub    tmux.Substate
		at     time.Time
		want   bool
	}{
		{"stale running hook, frame running", true, "running", StatusWaiting, tmux.SubstateRunning, sampled, true},
		{"idle read, frame running", true, "running", StatusIdle, tmux.SubstateRunning, sampled.Add(time.Millisecond), true},
		{"frame from an earlier pass", true, "running", StatusWaiting, tmux.SubstateRunning, sampled.Add(-time.Second), false},
		{"frame at the prompt", true, "running", StatusWaiting, tmux.SubstateIdleAtEmptyPrompt, sampled, false},
		{"Stop landed", true, "waiting", StatusWaiting, tmux.SubstateRunning, sampled, false},
		{"already running", true, "running", StatusRunning, tmux.SubstateRunning, sampled, false},
		{"error stays error", true, "running", StatusError, tmux.SubstateRunning, sampled, false},
		{"not Claude", false, "running", StatusWaiting, tmux.SubstateRunning, sampled, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := claudeTurnStillRunning(tc.claude, tc.hook, tc.st, tc.sub, tc.at, sampled); got != tc.want {
				t.Fatalf("claudeTurnStillRunning = %v, want %v", got, tc.want)
			}
		})
	}
}

// withoutDeepTurnScan makes the tail window the whole read, as for a turn whose
// prompt lies beyond every deep-scan window too.
func withoutDeepTurnScan(t *testing.T) {
	t.Helper()
	saved := turnDeepScanWindows
	turnDeepScanWindows = nil
	t.Cleanup(func() { turnDeepScanWindows = saved })
}
