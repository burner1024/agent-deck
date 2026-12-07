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
	menu := tmux.SubstateInteractiveMenu
	cases := []struct {
		name  string
		inst  *Instance
		facts TurnFacts
		hs    *HookStatus
		sub   Substate
		to    string
		want  bool
	}{
		{"stale running hook mid tool call", claude, interim, hook("running", "PreToolUse", text.Add(10*time.Second)), "", "waiting", true},
		{"no hook file", claude, interim, nil, "", "waiting", true},
		{"previous turn's Stop only", claude, interim, hook("waiting", "Stop", text.Add(-time.Minute)), "", "waiting", true},
		{"Stop after the text", claude, interim, hook("waiting", "Stop", now), "", "waiting", false},
		{"Stop in the text's second", claude, interim, hook("waiting", "Stop", text.Truncate(time.Second)), "", "waiting", false},
		{"permission prompt after the text", claude, interim, hook("waiting", "PermissionRequest", text.Add(time.Second)), "", "waiting", false},
		{"process exited after the text", claude, interim, hook("dead", "SessionEnd", now), "", "waiting", false},
		{"error status", claude, interim, hook("running", "PreToolUse", text), "", "error", false},
		{"final text", claude, TurnFacts{UUID: "y", At: text}, hook("running", "PreToolUse", text), "", "waiting", false},
		{"35-minute tool loop, running hook", claude, TurnFacts{UUID: "x", FinalTextPending: true, At: now.Add(-35 * time.Minute)}, hook("running", "PreToolUse", now.Add(-35*time.Minute)), "", "waiting", true},
		{"no hook, recent write", claude, TurnFacts{UUID: "x", FinalTextPending: true, At: now.Add(-35 * time.Minute), LastWrite: now.Add(-time.Minute)}, nil, "", "waiting", true},
		{"no hook, quiet past the bound", claude, TurnFacts{UUID: "x", FinalTextPending: true, At: now.Add(-interimHoldMax), LastWrite: now.Add(-interimHoldMax)}, nil, "", "waiting", false},
		{"dialog on the pane, no hook", claude, interim, nil, menu, "waiting", false},
		{"dialog on the pane, running hook", claude, interim, hook("running", "PreToolUse", text), menu, "waiting", false},
		{"no record time, running hook", claude, TurnFacts{UUID: "x", FinalTextPending: true}, hook("running", "PreToolUse", text), "", "waiting", true},
		{"no record time, no hook", claude, TurnFacts{UUID: "x", FinalTextPending: true}, nil, "", "waiting", false},
		{"not a Claude transcript", &Instance{ID: "c", Tool: "codex"}, interim, hook("running", "PreToolUse", text), "", "waiting", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := holdInterimTurn(tc.inst, tc.facts, tc.hs, tc.sub, tc.to, now); got != tc.want {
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
	// The mid-turn record's wake may have been gated or refused: the answer
	// that replaces it wakes the sender again.
	if f.woken[sib.ID] != 2 {
		t.Fatalf("the sender must be woken for the mid-turn record and for its replacement: %v", f.woken)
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
		{"cut", cut, fmt.Sprintf("text cut to %d of 9000 bytes; %s", len("The layer is pushed"), read)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			head := NudgeHeadline(tc.ev)
			if strings.Contains(head, "details are in this turn's context") || !strings.HasSuffix(head, " · "+tc.note) {
				t.Fatalf("headline = %q", head)
			}
			if body := FormatInboxRecords([]TransitionNotificationEvent{tc.ev}, "h"); !strings.Contains(body, "    ["+tc.note+"]\n") {
				t.Fatalf("record body = %q", body)
			}
			if h := drainContextHeader([]TransitionNotificationEvent{base, tc.ev}); !strings.Contains(h, "a record whose note says cut or mid-turn lacks the reply: run the command its note names") {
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

	// A remote child's id resolves on its remote: the note names that command.
	remote := interim
	remote.SourceRemote, remote.ChildSessionID = "far", RemoteScopedChildID("far", "child-9")
	if got := recordGapNote(remote); !strings.HasSuffix(got, "read it with `agent-deck remote far session output child-9`") {
		t.Fatalf("remote note = %q", got)
	}
	// The note prints where the header says it does, text or not.
	bare := cut
	bare.Text = ""
	if body := FormatInboxRecords([]TransitionNotificationEvent{bare}, "h"); !strings.Contains(body, "    [text cut to 0 of 9000 bytes; ") {
		t.Fatalf("a cut record with no text still carries its note: %q", body)
	}
	if got := DigestNudgeMessage(3, 2); strings.Contains(got, "details are in this turn's context") {
		t.Fatalf("digest line = %q", got)
	}
}

// The cut a producer makes at [inbox] max_text_bytes is on the record.
func TestRelayTurnEnd_CutTextIsMarked(t *testing.T) {
	f := newPR5Fixture(t)
	inboxConfigOverride = &InboxConfig{MaxTextBytes: 64}
	t.Cleanup(func() { inboxConfigOverride = nil })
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

// ageTranscript dates the transcript's last write age ago, past the flush-race
// window appendTurn keeps it inside.
func ageTranscript(t *testing.T, path string, age time.Duration) {
	t.Helper()
	past := time.Now().Add(-age)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
}

func fxCompactSummary(uuid string) string {
	return fxUser(uuid, "This session is being continued from a previous conversation that ran out of context.",
		map[string]any{"isCompactSummary": true})
}

func fxMeta(uuid, text string) string {
	return fxUser(uuid, text, map[string]any{"isMeta": true})
}

// A turn that ran tool calls but wrote no text yet is open, not lost: past
// the flush-race window it keeps its prompt and is held, not reported as an
// unclassified turn end.
func TestTurnFacts_ToolOnlyTurnIsOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.jsonl")
	lines := []string{fxHuman("u0", SendEnvelope("sender-1")+"\nrun the gate"), fxAssistantToolUse("tu0"), fxToolResult("tr0")}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ageTranscript(t, path, time.Minute)
	cache := &turnFactsCache{entries: map[string]turnFactsCacheEntry{}}
	facts, err := cache.Facts(path)
	if err != nil {
		t.Fatal(err)
	}
	if facts.Pending || !facts.FinalTextPending || facts.UUID != "" || facts.Trigger != TurnTriggerSend ||
		facts.FromID != "sender-1" || facts.PromptUUID != "u0" || facts.LastWrite.IsZero() {
		t.Fatalf("facts = %+v", facts)
	}
}

// The incident's other shape: the turn opens with a long tool call and no
// text. A pane read as waiting mid-call makes no record for the parent or
// the sender; the end_turn text is the one reply.
func TestRelayTurnEnd_ToolOnlyTurnMakesNoRecordMidTurn(t *testing.T) {
	f := newPR5Fixture(t)
	sib := pr5Sibling(f.child.ProjectPath)
	f.saveRegistry(t, sib)
	f.appendTurn(t, fxHuman("u0", SendEnvelope(sib.ID)+"\nland the release branch"), fxAssistantToolUse("uuid-tool"), fxToolResult("uuid-result"))
	ageTranscript(t, f.transcript, 3*time.Minute)
	writeHookEventForTest(t, f.child.ID, "running", "PreToolUse", time.Now().Add(-3*time.Minute))
	waiting := map[string]string{f.child.ID: "waiting", f.parent.ID: "waiting", sib.ID: "idle"}

	f.d.recordTerminalTurns("default", f.byID, waiting, nil)
	if got := childRecords(t, f); len(got) != 0 {
		t.Fatalf("a mid-turn flip made a parent record: %+v", got)
	}
	if got := readSenderRecords(t, sib.ID); len(got) != 0 {
		t.Fatalf("a mid-turn flip made a reply: %+v", got)
	}

	f.appendTurn(t, fxAssistantTextAt("uuid-final", "The release branch is pushed.", time.Now()))
	writeHookEventForTest(t, f.child.ID, "waiting", "Stop", time.Now())
	f.d.recordTerminalTurns("default", f.byID, waiting, nil)
	if got := readSenderRecords(t, sib.ID); len(got) != 1 || got[0].Text != "The release branch is pushed." || got[0].TurnTextInterim {
		t.Fatalf("want the end_turn reply: %+v", got)
	}
}

// A turn that stops with no text after its last tool call has ended: its
// newest text is the last it wrote, not marked mid-turn.
func TestRelayTurnEnd_StopWithNoFinalTextIsNotMidTurn(t *testing.T) {
	f := newPR5Fixture(t)
	sib := pr5Sibling(f.child.ProjectPath)
	f.saveRegistry(t, sib)
	start := time.Now().Add(-time.Minute).Truncate(time.Second)
	f.appendTurn(t, fxHuman("u0", SendEnvelope(sib.ID)+"\nclean up"),
		fxAssistantTextAt("uuid-text", "Cleaning up:", start), fxAssistantToolUse("uuid-tool"), fxToolResult("uuid-result"))
	writeHookEventForTest(t, f.child.ID, "waiting", "Stop", start.Add(5*time.Second))
	f.d.recordTerminalTurns("default", f.byID, map[string]string{f.child.ID: "waiting", f.parent.ID: "waiting", sib.ID: "idle"}, nil)
	got := readSenderRecords(t, sib.ID)
	if len(got) != 1 || got[0].TurnTextInterim || got[0].Text != "Cleaning up:" {
		t.Fatalf("a stopped turn's last text is its reply, not mid-turn: %+v", got)
	}
	if note := recordGapNote(got[0]); note != "" {
		t.Fatalf("no gap note for an ended turn: %q", note)
	}
}

// Each mid-turn stop of one turn replaces the pending record of the one
// before; the end_turn record replaces the last.
func TestRelayTurnEnd_SeveralMidTurnStopsLeaveOneRecord(t *testing.T) {
	f := newPR5Fixture(t)
	sib := pr5Sibling(f.child.ProjectPath)
	f.saveRegistry(t, sib)
	start := time.Now().Add(-time.Minute).Truncate(time.Second)
	waiting := map[string]string{f.child.ID: "waiting", f.parent.ID: "waiting", sib.ID: "idle"}
	f.appendTurn(t, fxHuman("u0", SendEnvelope(sib.ID)+"\ntwo steps"), fxAssistantTextAt("x1", "Step one:", start), fxAssistantToolUse("t1"))
	writeHookEventForTest(t, f.child.ID, "waiting", "PermissionRequest", start.Add(time.Second))
	f.d.recordTerminalTurns("default", f.byID, waiting, nil)

	f.appendTurn(t, fxToolResult("r1"), fxAssistantTextAt("x2", "Step two:", start.Add(10*time.Second)), fxAssistantToolUse("t2"))
	writeHookEventForTest(t, f.child.ID, "waiting", "PermissionRequest", start.Add(11*time.Second))
	f.d.recordTerminalTurns("default", f.byID, waiting, nil)
	got := readSenderRecords(t, sib.ID)
	if len(got) != 1 || got[0].TurnUUID != "x2" || !got[0].TurnTextInterim || got[0].SupersedesTurn != "x1" {
		t.Fatalf("the second mid-turn record must replace the first: %+v", got)
	}

	f.appendTurn(t, fxToolResult("r2"), fxAssistantTextAt("final", "Both steps done.", time.Now()))
	writeHookEventForTest(t, f.child.ID, "waiting", "Stop", time.Now())
	f.d.recordTerminalTurns("default", f.byID, waiting, nil)
	got = readSenderRecords(t, sib.ID)
	if len(got) != 1 || got[0].Text != "Both steps done." || got[0].TurnTextInterim || got[0].SupersedesTurn != "x2" {
		t.Fatalf("want only the end_turn reply: %+v", got)
	}
}

// A mid-turn record belongs to its own turn. The turn is interrupted and a
// person starts another whose prompt no scan reaches: that turn neither
// replaces the mid-turn record nor answers its sender.
func TestRelayTurnEnd_AnotherTurnNeitherSupersedesNorInheritsTheSender(t *testing.T) {
	withoutDeepTurnScan(t)
	f := newPR5Fixture(t)
	sib := pr5Sibling(f.child.ProjectPath)
	f.saveRegistry(t, sib)
	start := time.Now().Add(-2 * time.Minute).Truncate(time.Second)
	waiting := map[string]string{f.child.ID: "waiting", f.parent.ID: "waiting", sib.ID: "idle"}
	f.appendTurn(t, fxHuman("u0", SendEnvelope(sib.ID)+"\ndeploy it"), fxAssistantTextAt("x", "Deploying now:", start), fxAssistantToolUse("t0"))
	writeHookEventForTest(t, f.child.ID, "waiting", "PermissionRequest", start.Add(time.Second))
	f.d.recordTerminalTurns("default", f.byID, waiting, nil)
	if got := readSenderRecords(t, sib.ID); len(got) != 1 || !got[0].TurnTextInterim {
		t.Fatalf("setup: the mid-turn record: %+v", got)
	}

	lines := []string{fxToolResult("r0"), fxUser("i0", "[Request interrupted by user for tool use]", nil), fxHuman("u1", "what changed today?")}
	for i := 0; i < turnScanTailLines; i++ {
		lines = append(lines, fxAssistantToolUse(fmt.Sprintf("tu%d", i)), fxToolResult(fmt.Sprintf("tr%d", i)))
	}
	lines = append(lines, fxAssistantTextAt("a1", "Two commits landed.", time.Now()))
	f.appendTurn(t, lines...)
	writeHookEventForTest(t, f.child.ID, "waiting", "Stop", time.Now())
	f.d.recordTerminalTurns("default", f.byID, waiting, nil)

	if got := readSenderRecords(t, sib.ID); len(got) != 1 || got[0].TurnUUID != "x" {
		t.Fatalf("the sender keeps its own turn's record and gets no other: %+v", got)
	}
	parent := childRecords(t, f)
	if len(parent) != 2 || parent[1].TurnUUID != "a1" || parent[1].SupersedesTurn != "" || parent[1].FromID != "" {
		t.Fatalf("the later turn is its own record: %+v", parent)
	}
}

// A long turn's reply reaches its sender through the daemon: its prompt
// lies past the 512 KB tail.
func TestRelayTurnEnd_LongTurnReplyReachesSender(t *testing.T) {
	f := newPR5Fixture(t)
	sib := pr5Sibling(f.child.ProjectPath)
	f.saveRegistry(t, sib)
	f.appendTurn(t, fxHuman("u0", SendEnvelope(sib.ID)+"\nrun the gate"), fxAssistantText("a0", "Running it:"), fxAssistantToolUse("tu"),
		fxBigToolResult("r-big", 600*1024), fxAssistantTextAt("a-final", "The gate passed.", time.Now()))
	writeHookEventForTest(t, f.child.ID, "waiting", "Stop", time.Now())
	f.d.recordTerminalTurns("default", f.byID, map[string]string{f.child.ID: "waiting", f.parent.ID: "waiting", sib.ID: "idle"}, nil)
	got := readSenderRecords(t, sib.ID)
	if len(got) != 1 || got[0].Text != "The gate passed." || got[0].Trigger != TurnTriggerSend || got[0].FromID != sib.ID {
		t.Fatalf("want the reply at the sender: %+v", got)
	}
}

// A compaction summary or a Skill expansion inside a turn is not its prompt.
func TestClassifyTranscriptTail_PromptPastMidTurnRecords(t *testing.T) {
	prompt := fxHuman("u0", SendEnvelope("sender-1")+"\nship it")
	cases := []struct {
		name  string
		lines []string
	}{
		{"compaction mid-turn", []string{prompt, fxAssistantToolUse("t0"), fxToolResult("r0"), fxCompactSummary("c1"), fxAssistantText("a1", "Shipped.")}},
		{"compaction while a tool runs", []string{prompt, fxAssistantToolUse("t0"), fxToolResult("r0"), fxCompactSummary("c1"), fxAssistantText("a1", "Shipping:"), fxAssistantToolUse("t1")}},
		{"Skill expansion", []string{prompt, fxAssistantToolUse("t0"), fxToolResult("r0"), fxMeta("m1", "Base directory for this skill: x"), fxAssistantText("a1", "Shipped.")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := classifyTranscriptTail(tc.lines)
			if f.Trigger != TurnTriggerSend || f.FromID != "sender-1" || f.PromptUUID != "u0" {
				t.Fatalf("facts = %+v", f)
			}
		})
	}
	// A command's meta expansion still starts its turn.
	f := classifyTranscriptTail([]string{fxAssistantText("a0", "old"), fxUser("c0", "<command-name>/review</command-name>", nil),
		fxMeta("m0", "Review the diff."), fxAssistantText("a1", "Reviewed.")})
	if f.Trigger != TurnTriggerSystem || f.PromptUUID != "m0" || !f.TypedCommand {
		t.Fatalf("command expansion: %+v", f)
	}
}

// A turn that keeps growing past the tail window is deep-scanned once; a
// new prompt past the window is scanned again.
func TestTurnFacts_DeepScanOncePerTurn(t *testing.T) {
	reads := 0
	saved := turnDeepRead
	turnDeepRead = func(path string, n int, maxBytes int64) ([]string, error) {
		reads++
		return saved(path, n, maxBytes)
	}
	t.Cleanup(func() { turnDeepRead = saved })
	path := filepath.Join(t.TempDir(), "t.jsonl")
	var lines []string
	write := func(more ...string) {
		lines = append(lines, more...)
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		future := time.Now().Add(time.Duration(len(lines)) * time.Second)
		_ = os.Chtimes(path, future, future)
	}
	cache := &turnFactsCache{entries: map[string]turnFactsCacheEntry{}}
	facts := func() TurnFacts {
		t.Helper()
		f, err := cache.Facts(path)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}

	write(fxHuman("u0", SendEnvelope("sender-1")+"\nrun"), fxAssistantText("a0", "Running:"), fxAssistantToolUse("t0"),
		fxBigToolResult("r0", 600*1024), fxAssistantText("a1", "Still going:"))
	if f := facts(); f.FromID != "sender-1" || reads == 0 {
		t.Fatalf("first scan: reads=%d %+v", reads, f)
	}
	reads = 0
	write(fxAssistantToolUse("t1"), fxToolResult("r1"), fxAssistantText("a2", "Nearly there:"))
	if f := facts(); f.FromID != "sender-1" || f.PromptUUID != "u0" || reads != 0 {
		t.Fatalf("the same turn grew: reads=%d %+v", reads, f)
	}
	write(fxHuman("u1", SendEnvelope("sender-2")+"\nagain"), fxAssistantToolUse("t2"), fxBigToolResult("r2", 600*1024), fxAssistantText("a3", "Done."))
	if f := facts(); f.FromID != "sender-2" || f.PromptUUID != "u1" || reads == 0 {
		t.Fatalf("a new turn past the window: reads=%d %+v", reads, f)
	}
}

// The comms ledger's delivery headers say no re-read is needed unless a
// record says it was cut: a capped record says so and names the command.
func TestCommsIngest_CutTextSaysWhereTheRestIs(t *testing.T) {
	f := newCommsFixture(t)
	inboxConfigOverride = &InboxConfig{MaxTextBytes: 64}
	t.Cleanup(func() { inboxConfigOverride = nil })
	long := strings.TrimSpace(strings.Repeat("word ", 40))
	at := time.Now().Add(-time.Minute)
	f.appendTurn(t, fxHuman("u1", "report"), fxAssistantTextAt("a1", long, at))
	spoolTurn(t, CommsSpoolEntry{Harness: "claude", Event: "Stop", Instance: f.child.ID, Text: long, TranscriptPath: f.transcript, TSignal: at.UnixMilli() + 100})
	f.d.ingestCommsSpool("default", f.byID)
	recs := f.ledgerRecords(t)
	want := " [text cut; read it with `agent-deck session output " + f.child.ID + "`]"
	if len(recs) != 1 || !strings.HasSuffix(recs[0].Text, want) {
		t.Fatalf("ledger records: %+v", recs)
	}
}
