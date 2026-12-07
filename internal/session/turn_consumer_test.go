package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/procowner"
	"github.com/asheshgoplani/agent-deck/internal/tmux"
)

// Turn consumer tests: a hooked Claude child's spool entries and transcript,
// driven through consumeTurns, read back from the inboxes they land in.

type tcFixture struct {
	*pr5Fixture
	sib *Instance
	now time.Time
}

func newTCFixture(t *testing.T) *tcFixture {
	t.Helper()
	sib := NewInstanceWithTool("asker", t.TempDir(), "claude")
	sib.ID = "sib-tc"
	sib.Status = StatusWaiting
	f := &tcFixture{pr5Fixture: newPR5Fixture(t, sib), sib: sib, now: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)}
	prevNow, prevPane := turnNow, turnPanePID
	turnNow = func() time.Time { return f.now }
	turnPanePID = func(*Instance) (int, error) { return 0, errNoPane }
	t.Cleanup(func() { turnNow, turnPanePID = prevNow, prevPane })
	t.Cleanup(func() {
		if t.Failed() {
			b, _ := json.MarshalIndent(loadTurnConsumerState("default", f.child.ID), "", " ")
			t.Logf("consumer state: %s", b)
			t.Logf("parent inbox: %+v", f.inboxRecords(t))
			sc, ok := transcriptBackgroundScanFor(f.child)
			work, _ := mergeBackgroundWork(tmux.BackgroundWork{}, sc, ok, time.Time{}, f.now)
			t.Logf("background scan ok=%v %+v; work %+v in flight %v", ok, sc, work, work.InFlight())
		}
	})
	return f
}

func (f *tcFixture) spool(t *testing.T, kind, promptID string, mod func(*TurnSpoolEntry)) {
	t.Helper()
	// The transcript's size when the hook runs, as the hook reads it.
	size := int64(-1)
	if info, err := os.Stat(f.transcript); err == nil {
		size = info.Size()
	}
	e := TurnSpoolEntry{Kind: kind, Instance: f.child.ID, SessionID: f.child.ClaudeSessionID, PromptID: promptID,
		Transcript: f.transcript, Size: size, TSignal: f.now.UnixMilli()}
	if mod != nil {
		mod(&e)
	}
	if _, err := WriteTurnSpool(e); err != nil {
		t.Fatalf("WriteTurnSpool: %v", err)
	}
	f.now = f.now.Add(time.Millisecond)
}

func (f *tcFixture) prompt(t *testing.T, promptID, text string) {
	t.Helper()
	f.spool(t, TurnKindPrompt, promptID, func(e *TurnSpoolEntry) { e.Prompt, e.Sender = text, PromptSender(text) })
}

func (f *tcFixture) stop(t *testing.T, promptID, text string, active bool) {
	t.Helper()
	f.spool(t, TurnKindStop, promptID, func(e *TurnSpoolEntry) { e.Text, e.HasText, e.StopHookActive, e.Sync = text, true, active, true })
}

func (f *tcFixture) pass(status string) {
	f.d.consumeTurns("default", f.byID, map[string]string{f.child.ID: status, f.parent.ID: "waiting", f.sib.ID: "waiting"})
}

func (f *tcFixture) wait(d time.Duration) { f.now = f.now.Add(d) }

func tcPrompt(uuid, promptID, text string) string {
	return fxUser(uuid, text, map[string]any{"promptId": promptID, "turnOrigin": "human", "origin": map[string]any{"kind": "human"}})
}

func tcFeedback(uuid, promptID, reason string) string {
	return fxUser(uuid, "Stop hook feedback:\n"+reason, map[string]any{"promptId": promptID, "isMeta": true})
}

// tcNotification is a workflow's task notification as Claude Code writes it:
// its markup unescaped (json.Marshal would write \u003c, which no transcript
// holds).
func tcNotification(uuid, taskID string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string]any{"type": "user", "uuid": uuid, "isSidechain": false,
		"turnOrigin": "task_notification", "origin": map[string]any{"kind": "task-notification"},
		"message": map[string]any{"role": "user", "content": "<task-notification>\n<task-id>" + taskID +
			"</task-id>\n<status>completed</status>\n<summary>Dynamic workflow completed</summary>\n</task-notification>"}})
	return strings.TrimSpace(b.String())
}

func tcStopSummary() string {
	b, _ := json.Marshal(map[string]any{"type": "system", "subtype": "stop_hook_summary", "isSidechain": false, "preventedContinuation": false})
	return string(b)
}

func tcAPIError(uuid string) string {
	b, _ := json.Marshal(map[string]any{"type": "assistant", "uuid": uuid, "isSidechain": false, "isApiErrorMessage": true,
		"apiErrorStatus": 400, "error": "invalid_request",
		"message": map[string]any{"role": "assistant", "content": []map[string]any{{"type": "text", "text": "API Error: 400"}}}})
	return string(b)
}

func tcAssistantStop(uuid, text, stop string) string {
	b, _ := json.Marshal(map[string]any{"type": "assistant", "uuid": uuid, "isSidechain": false,
		"message": map[string]any{"role": "assistant", "stop_reason": stop, "content": []map[string]any{{"type": "text", "text": text}}}})
	return string(b)
}

func childTexts(recs []TransitionNotificationEvent, child string) []string {
	var out []string
	for _, r := range recs {
		if r.ChildSessionID == child {
			out = append(out, r.Text)
		}
	}
	return out
}

func (f *tcFixture) parentTexts(t *testing.T) []string {
	return childTexts(f.inboxRecords(t), f.child.ID)
}

func (f *tcFixture) senderTexts(t *testing.T) []string {
	return childTexts(readSenderRecords(t, f.sib.ID), f.child.ID)
}

func eqTexts(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("%s = %q, want %q", what, got, want)
	}
}

// A plain turn: the Stop's text is the reply, recorded once at turn_duration
// under the prompt key, to the parent and the sender.
func TestTurnConsumer_StopAndTurnDurationRecordOnce(t *testing.T) {
	f := newTCFixture(t)
	f.prompt(t, "p1", SendEnvelope(f.sib.ID)+"\nwhich port?")
	f.pass("running")
	f.appendTurn(t, tcPrompt("u1", "p1", SendEnvelope(f.sib.ID)+"\nwhich port?"), fxAssistantText("a1", "8443"))
	f.stop(t, "p1", "8443", false)
	f.pass("running")
	eqTexts(t, "before turn_duration", f.parentTexts(t))
	f.appendTurn(t, tcStopSummary(), fxTurnDuration(0))
	f.pass("waiting")
	f.pass("waiting")
	eqTexts(t, "parent", f.parentTexts(t), "8443")
	eqTexts(t, "sender", f.senderTexts(t), "8443")
	rec := f.inboxRecords(t)[len(f.inboxRecords(t))-1]
	if rec.LastOutputHash != PromptKeySignal("p1#0") || rec.TurnUUID != "a1" || rec.PromptKey != "p1#0" {
		t.Fatalf("record identity = (%q, %q, %q), want (turn:p:p1#0, a1, p1#0)", rec.LastOutputHash, rec.TurnUUID, rec.PromptKey)
	}
}

// Change 1: our own Stop block ends the turn for its senders with the
// blocked Stop's text; the continuation is an inbox turn for the parent.
func TestTurnConsumer_OwnBlockEndsTurnForSenders(t *testing.T) {
	f := newTCFixture(t)
	f.prompt(t, "p1", SendEnvelope(f.sib.ID)+"\nstatus?")
	f.appendTurn(t, tcPrompt("u1", "p1", SendEnvelope(f.sib.ID)+"\nstatus?"), fxAssistantText("a1", "first answer"))
	f.stop(t, "p1", "first answer", false)
	f.spool(t, TurnKindStopBlocked, "p1", nil)
	f.pass("running")
	eqTexts(t, "sender after our block", f.senderTexts(t), "first answer")
	f.appendTurn(t, tcFeedback("u2", "p1", "[INBOX] 1 record"), tcStopSummary(), fxAssistantText("a2", "handled the inbox"))
	f.stop(t, "p1", "handled the inbox", true)
	f.appendTurn(t, fxTurnDuration(0))
	f.pass("waiting")
	eqTexts(t, "sender", f.senderTexts(t), "first answer")
	eqTexts(t, "parent", f.parentTexts(t), "first answer", "handled the inbox")
	last := f.inboxRecords(t)[len(f.inboxRecords(t))-1]
	if last.Trigger != TurnTriggerInbox || last.FromID != "" || last.PromptKey != "p1#1" {
		t.Fatalf("continuation record = trigger %q from %q key %q, want inbox, none, p1#1", last.Trigger, last.FromID, last.PromptKey)
	}
}

// Change 6 and probe P2: a Stop another hook blocks writes a feedback record
// and a stop_hook_summary but no turn_duration; the turn ends only at the
// continuation's turn_duration, with the continuation's text.
func TestTurnConsumer_ForeignBlockWaitsForTurnDuration(t *testing.T) {
	f := newTCFixture(t)
	f.prompt(t, "p1", SendEnvelope(f.sib.ID)+"\ndo it")
	f.appendTurn(t, tcPrompt("u1", "p1", SendEnvelope(f.sib.ID)+"\ndo it"), fxAssistantText("a1", "rejected text"))
	f.stop(t, "p1", "rejected text", false)
	f.appendTurn(t, tcFeedback("u2", "p1", "lint failed"), tcStopSummary())
	f.pass("running")
	f.wait(time.Minute)
	f.pass("waiting")
	eqTexts(t, "after a blocked Stop", f.parentTexts(t))
	f.appendTurn(t, fxAssistantText("a3", "fixed and done"))
	f.stop(t, "p1", "fixed and done", true)
	f.appendTurn(t, tcStopSummary(), fxTurnDuration(0))
	f.pass("waiting")
	eqTexts(t, "parent", f.parentTexts(t), "fixed and done")
	eqTexts(t, "sender", f.senderTexts(t), "fixed and done")
}

// Change 6: a turn recorded by a fallback that a Stop hook then sends on gets
// one follow-up record when it ends again; a late Stop of the same
// continuation is dropped.
func TestTurnConsumer_FollowUpAndLateStop(t *testing.T) {
	f := newTCFixture(t)
	f.prompt(t, "p1", "go")
	f.appendTurn(t, tcPrompt("u1", "p1", "go"), fxAssistantText("a1", "part one"), fxTurnDuration(0))
	f.pass("waiting")
	f.wait(turnStopWait + time.Second)
	f.pass("waiting") // rule (c): turn_duration and no Stop for the bound
	eqTexts(t, "after rule (c)", f.parentTexts(t), "part one")
	f.stop(t, "p1", "part one", false) // the late Stop of the recorded continuation
	f.pass("waiting")
	eqTexts(t, "after the late Stop", f.parentTexts(t), "part one")
	f.appendTurn(t, tcFeedback("u2", "p1", "more"), fxAssistantText("a2", "part two"))
	f.stop(t, "p1", "part two", true)
	f.appendTurn(t, fxTurnDuration(0))
	f.pass("waiting")
	got := f.parentTexts(t)
	if len(got) != 2 || !strings.HasPrefix(got[1], "follows an earlier reply of this turn") || !strings.HasSuffix(got[1], "part two") {
		t.Fatalf("parent = %q, want the first reply then one follow-up with part two", got)
	}
}

// Change 2: the background-repeat noise rule still applies; the prompt key is
// the identity for the same-turn rule only.
func TestTurnConsumer_NoiseRuleKeepsBackgroundRepeat(t *testing.T) {
	prev := &TurnJournalEntry{Status: "waiting", TextHash: turnTextHash("tick"), PromptKey: "p1#0"}
	bg := TurnFacts{Trigger: TurnTriggerTask, Text: "tick", TextHash: turnTextHash("tick"), PromptKey: "p2#0"}
	if got := ClassifyTurnTier(bg, "waiting", prev); got != TurnTierNoise {
		t.Fatalf("repeated background text under a new prompt key = %q, want noise", got)
	}
	human := bg
	human.Trigger = TurnTriggerHuman
	if got := ClassifyTurnTier(human, "waiting", prev); got == TurnTierNoise {
		t.Fatalf("a new human turn with the same text is noise; want a record")
	}
	same := human
	same.PromptKey = "p1#0"
	if got := ClassifyTurnTier(same, "waiting", prev); got != TurnTierNoise {
		t.Fatalf("the same prompt key again = %q, want noise", got)
	}
}

// Change 5: the remote export renders a consumer record under its prompt key.
func TestTurnConsumer_JournalRendersPromptKey(t *testing.T) {
	ev := journalTurnEvent(TurnJournalEntry{Child: "c", Status: "waiting", UUID: "a9", TextHash: "h", PromptKey: "p1#0", ExtraFrom: []string{"x"}}, false)
	if ev.LastOutputHash != "turn:p:p1#0" || ev.TurnUUID != "a9" || len(ev.ExtraFrom) != 1 {
		t.Fatalf("journalTurnEvent = (%q, %q, %v), want (turn:p:p1#0, a9, [x])", ev.LastOutputHash, ev.TurnUUID, ev.ExtraFrom)
	}
}

// Change 11 and probe P3: StopFailure ends the turn with the API error.
func TestTurnConsumer_StopFailureEndsTurn(t *testing.T) {
	f := newTCFixture(t)
	f.prompt(t, "p1", SendEnvelope(f.sib.ID)+"\ntry")
	f.appendTurn(t, tcPrompt("u1", "p1", SendEnvelope(f.sib.ID)+"\ntry"), tcAPIError("a1"))
	f.spool(t, TurnKindStopFailure, "p1", func(e *TurnSpoolEntry) { e.Text, e.HasText = "API Error: 400 bad", true })
	f.pass("waiting")
	eqTexts(t, "sender", f.senderTexts(t), "ended with API error: API Error: 400 bad")
}

// SessionEnd closes a turn only the transcript shows (its prompt was never
// spooled), even when SessionEnd is the child's first spool entry.
func TestTurnConsumer_SessionEndClosesTranscriptOnlyTurn(t *testing.T) {
	f := newTCFixture(t)
	f.appendTurn(t, fxHuman("u1", "migrate"), fxAssistantText("a1", "Running the migration now."))
	f.spool(t, TurnKindSessionEnd, "", nil)
	f.pass("waiting")
	eqTexts(t, "parent", f.parentTexts(t), "the session stopped mid-turn; this is its last text:\nRunning the migration now.")
}

// Change 11: without StopFailure (no hook for it), an API error record as the
// newest record, no Stop and no growth for the bound ends the turn.
func TestTurnConsumer_APIErrorFallback(t *testing.T) {
	f := newTCFixture(t)
	f.prompt(t, "p1", "try")
	f.appendTurn(t, tcPrompt("u1", "p1", "try"), tcAPIError("a1"))
	f.pass("waiting")
	eqTexts(t, "at once", f.parentTexts(t))
	f.wait(turnStopWait + time.Second)
	f.pass("waiting")
	eqTexts(t, "parent", f.parentTexts(t), "ended with API error 400/invalid_request")
}

// Change 11: a send whose prompt never became a turn (no prompt record) gets a
// note, not a reply.
func TestTurnConsumer_BlockedSendNote(t *testing.T) {
	f := newTCFixture(t)
	f.appendTurn(t, fxHuman("u0", "earlier"))
	f.prompt(t, "p1", SendEnvelope(f.sib.ID)+"\nhello")
	f.pass("waiting")
	f.wait(turnStopWait + time.Second)
	f.pass("waiting")
	recs := readSenderRecords(t, f.sib.ID)
	if len(recs) != 1 || recs[0].Note != TurnNoteNoTurn || recs[0].Tier != TurnTierInfo {
		t.Fatalf("sender records = %+v, want one info no_turn note", recs)
	}
	eqTexts(t, "parent", f.parentTexts(t), "your message did not start a turn")
}

// Change 11: a build without turn_duration ends a turn on its stop_reason
// after the bound.
func TestTurnConsumer_StopReasonFallbackWithoutTurnDuration(t *testing.T) {
	f := newTCFixture(t)
	f.prompt(t, "p1", "go")
	f.appendTurn(t, tcPrompt("u1", "p1", "go"), tcAssistantStop("a1", "done here", "end_turn"))
	f.stop(t, "p1", "done here", false)
	f.pass("waiting")
	eqTexts(t, "at once", f.parentTexts(t))
	f.wait(turnStopWait + time.Second)
	f.pass("waiting")
	eqTexts(t, "parent", f.parentTexts(t), "done here")
}

// Change 7: a send turn that ends with background work in flight records
// nothing and owes the sender; the next turn that ends with none pays it,
// whatever started that turn.
func TestTurnConsumer_OwedSenderPaidOnAnyTrigger(t *testing.T) {
	f := newTCFixture(t)
	f.prompt(t, "p1", SendEnvelope(f.sib.ID)+"\nrun it")
	f.appendTurn(t, tcPrompt("u1", "p1", SendEnvelope(f.sib.ID)+"\nrun it"))
	f.appendTurn(t, fxWorkflowLaunch("wf1", "build")...)
	f.appendTurn(t, fxAssistantText("a1", "launched"))
	f.stop(t, "p1", "launched", false)
	f.appendTurn(t, fxTurnDuration(1))
	f.pass("waiting")
	eqTexts(t, "parent while work runs", f.parentTexts(t))
	eqTexts(t, "sender while work runs", f.senderTexts(t))
	f.prompt(t, "p2", "a person types")
	f.appendTurn(t, tcNotification("u2", "wf1"), tcPrompt("u3", "p2", "a person types"), fxAssistantText("a3", "build passed"))
	f.stop(t, "p2", "build passed", false)
	f.appendTurn(t, fxTurnDuration(0))
	f.pass("waiting")
	eqTexts(t, "sender", f.senderTexts(t), "build passed")
}

// Change 7: main's held-send memory is off for a child the consumer owns.
func TestTurnConsumer_HeldSendOffForOwnedChild(t *testing.T) {
	f := newTCFixture(t)
	f.prompt(t, "p1", "hi")
	f.pass("running")
	if !f.d.turnOwned("default", f.child) {
		t.Fatal("precondition: the child is owned after its first spool entry")
	}
	f.appendTurn(t, fxHuman("u0", SendEnvelope(f.sib.ID)+"\nrun"))
	f.appendTurn(t, fxWorkflowLaunch("wf1", "build")...)
	f.appendTurn(t, fxAssistantText("a0", "launched"), fxTurnDuration(1))
	running := map[string]string{f.child.ID: "running"}
	stop := map[string]hookTransitionCandidate{f.child.ID: {ToStatus: "waiting", Timestamp: time.Now(), Event: "Stop"}}
	f.d.emitHookTransitionCandidates("default", f.byID, running, running, stop)
	if loadHeldSend(f.child.ID) != nil {
		t.Fatal("the hook candidate path remembered a held send for an owned child")
	}
}

// Change 8: a consumer record never spends a restart token.
func TestTurnConsumer_KeepsRestartToken(t *testing.T) {
	f := newTCFixture(t)
	f.appendTurn(t, fxHuman("u0", "before"))
	noteRestartToken(f.child, time.Now())
	if _, ok := readRestartToken(f.child.ID); !ok {
		t.Skip("restart token not writable in this layout")
	}
	f.prompt(t, "p1", "go")
	f.appendTurn(t, tcPrompt("u1", "p1", "go"), fxAssistantText("a1", "ok"))
	f.stop(t, "p1", "ok", false)
	f.appendTurn(t, fxTurnDuration(0))
	f.pass("waiting")
	eqTexts(t, "parent", f.parentTexts(t), "ok")
	if _, ok := readRestartToken(f.child.ID); !ok {
		t.Fatal("the consumer's record spent the restart token")
	}
}

// Change 8: the error note needs two samples and goes out once per turn.
func TestTurnConsumer_ErrorNoteTwoSamplesOncePerTurn(t *testing.T) {
	f := newTCFixture(t)
	f.prompt(t, "p1", "go")
	f.appendTurn(t, tcPrompt("u1", "p1", "go"))
	f.pass("error")
	eqTexts(t, "after one sample", f.parentTexts(t))
	f.pass("error")
	f.pass("error")
	eqTexts(t, "after three samples", f.parentTexts(t), "error on screen; the turn has not ended")
}

// Change 8: attention notes are one per turn, replaced while pending, info
// tier, and do not wake the sender.
func TestTurnConsumer_AttentionNoteReplacedInfo(t *testing.T) {
	f := newTCFixture(t)
	f.prompt(t, "p1", SendEnvelope(f.sib.ID)+"\nedit it")
	f.appendTurn(t, tcPrompt("u1", "p1", SendEnvelope(f.sib.ID)+"\nedit it"))
	f.spool(t, TurnKindAttention, "p1", func(e *TurnSpoolEntry) { e.ToolName = "Bash" })
	f.pass("waiting")
	f.spool(t, TurnKindAttention, "p1", func(e *TurnSpoolEntry) { e.ToolName = "Edit" })
	f.pass("waiting")
	recs := readSenderRecords(t, f.sib.ID)
	if len(recs) != 1 || recs[0].Text != "waiting on a permission prompt: Edit" || recs[0].Tier != TurnTierInfo {
		t.Fatalf("sender records = %+v, want one info note naming Edit", recs)
	}
	if f.woken[f.sib.ID] != 0 {
		t.Fatalf("the sender was woken %d times for a note", f.woken[f.sib.ID])
	}
}

// Change 3: a reply copy that keeps failing is retried a bounded number of
// times, then dead-lettered.
func TestTurnConsumer_ReplyRetryBoundedThenDeadLetter(t *testing.T) {
	f := newTCFixture(t)
	st := &turnConsumerState{Hooked: true, Replies: []pendingReply{{FailedReply: FailedReply{SenderID: "gone-sender",
		Event: TransitionNotificationEvent{ChildSessionID: f.child.ID, PromptKey: "p1#0", Text: "x"}}, Attempts: 1}}}
	f.byID["gone-sender"] = &Instance{ID: "gone-sender", Tool: "claude"}
	// An inbox path that is a file makes every commit to it fail.
	if err := os.MkdirAll(filepath.Dir(InboxPathFor("gone-sender")), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(InboxPathFor("gone-sender"), 0o700); err != nil {
		t.Fatal(err)
	}
	p := &childTurnPass{d: f.d, profile: "default", inst: f.child, byID: f.byID, now: f.now, st: st}
	for i := 0; i < turnReplyAttempts; i++ {
		p.retryReplies()
	}
	if len(st.Replies) != 0 {
		t.Fatalf("replies left after %d attempts: %d", turnReplyAttempts, len(st.Replies))
	}
	if _, err := os.Stat(DeadLetterPathFor(f.child.ID)); err != nil {
		t.Fatalf("no dead letter for the child: %v", err)
	}
}

// Change 3: the spool's hard cap gives up attention entries first, then
// refuses; the TTL prunes old entries; the consumer's lock is its own.
func TestTurnSpool_CapTTLAndLock(t *testing.T) {
	reviewTestHome(t, "default")
	dir := turnSpoolInstanceDir("cap")
	for i := 0; i < turnSpoolMaxFiles; i++ {
		kind := TurnKindPrompt
		if i < 3 {
			kind = TurnKindAttention
		}
		if _, err := WriteTurnSpool(TurnSpoolEntry{Kind: kind, Instance: "cap", TSignal: int64(1000 + i)}); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	if _, err := WriteTurnSpool(TurnSpoolEntry{Kind: TurnKindStop, Instance: "cap", TSignal: 9_000_000}); err != nil {
		t.Fatalf("a Stop at the cap with attention entries to drop: %v", err)
	}
	for _, e := range ReadTurnSpool("cap") {
		if e.Kind == TurnKindAttention && e.TSignal == 1000 {
			t.Fatal("the oldest attention entry survived the cap")
		}
	}
	for i := 0; i < 3; i++ {
		_, _ = WriteTurnSpool(TurnSpoolEntry{Kind: TurnKindStop, Instance: "cap", TSignal: int64(9_000_001 + i)})
	}
	if _, err := WriteTurnSpool(TurnSpoolEntry{Kind: TurnKindStop, Instance: "cap", TSignal: 9_100_000}); err == nil {
		t.Fatal("a full spool with no attention entries accepted another entry")
	}
	old := time.Now().Add(-turnSpoolTTL - time.Hour)
	for _, name := range turnSpoolNames(dir)[:10] {
		_ = os.Chtimes(filepath.Join(dir, name), old, old)
	}
	before := len(turnSpoolNames(dir))
	PruneTurnSpool(time.Now())
	if got := len(turnSpoolNames(dir)); got != before-10 {
		t.Fatalf("after the TTL prune %d entries, want %d", got, before-10)
	}
	lock, err := lockTurnConsumer("default")
	if err != nil {
		t.Fatalf("lock: %v", err)
	}
	defer lock.Close()
	if _, err := lockTurnConsumer("default"); err == nil {
		t.Fatal("a second consumer took the same profile's lock")
	}
	if !strings.Contains(lock.Name(), "turn-spool") || strings.HasSuffix(lock.Name(), "daemon.lock") {
		t.Fatalf("lock file %q is not the turn spool's own", lock.Name())
	}
}

// fakeProber is a process table for the PID rules.
type fakeProber struct{ procs map[int]procowner.ProcInfo }

func (fakeProber) Name() string            { return "fake" }
func (fakeProber) BootID() (string, error) { return "boot", nil }
func (p fakeProber) Inspect(pid int) (procowner.ProcInfo, error) {
	if info, ok := p.procs[pid]; ok {
		return info, nil
	}
	return procowner.ProcInfo{}, procowner.ErrNoProcess
}
func (p fakeProber) Descendants(root procowner.ProcInfo) ([]procowner.ProcInfo, error) {
	var out []procowner.ProcInfo
	frontier := []int{root.PID}
	for len(frontier) > 0 {
		next := frontier[0]
		frontier = frontier[1:]
		for _, info := range p.procs {
			if info.PPID == next {
				out = append(out, info)
				frontier = append(frontier, info.PID)
			}
		}
	}
	return out, nil
}

func withProber(t *testing.T, procs ...procowner.ProcInfo) fakeProber {
	t.Helper()
	p := fakeProber{procs: map[int]procowner.ProcInfo{}}
	for _, info := range procs {
		p.procs[info.PID] = info
	}
	prev := claudeProcProber
	claudeProcProber = func() procowner.Prober { return p }
	t.Cleanup(func() { claudeProcProber = prev })
	return p
}

func writePIDRecord(t *testing.T, configDir string, pid int, kind string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(configDir, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{"pid": pid, "procStart": "s", "kind": kind})
	if err := os.WriteFile(filepath.Join(configDir, "sessions", itoa64(int64(pid))+".json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Change 9: the hook finds its Claude process and flags a nested one; the
// consumer drops a nested Claude's entries and a live Claude outside the
// pane's tree.
func TestTurnConsumer_PaneOwnClaudeOnly(t *testing.T) {
	f := newTCFixture(t)
	cfg := t.TempDir()
	writePIDRecord(t, cfg, 200, "interactive") // the pane's Claude
	writePIDRecord(t, cfg, 300, "interactive") // a nested claude -p under it
	writePIDRecord(t, cfg, 900, "interactive") // a Claude in another pane
	withProber(t,
		procowner.ProcInfo{PID: 100, PPID: 1, StartID: "s"},
		procowner.ProcInfo{PID: 200, PPID: 100, StartID: "s"},
		procowner.ProcInfo{PID: 250, PPID: 200, StartID: "s"},
		procowner.ProcInfo{PID: 300, PPID: 250, StartID: "s"},
		procowner.ProcInfo{PID: 310, PPID: 300, StartID: "s"},
		procowner.ProcInfo{PID: 900, PPID: 1, StartID: "s"},
		procowner.ProcInfo{PID: 910, PPID: 900, StartID: "s"},
	)
	turnPanePID = func(*Instance) (int, error) { return 100, nil }
	nested, ok := FindClaudeProc(310, cfg)
	if !ok || nested.PID != 300 || !nested.Nested {
		t.Fatalf("FindClaudeProc(nested hook) = %+v %v, want pid 300 nested", nested, ok)
	}
	own, ok := FindClaudeProc(250, cfg)
	if !ok || own.PID != 200 || own.Nested {
		t.Fatalf("FindClaudeProc(pane hook) = %+v %v, want pid 200 not nested", own, ok)
	}
	other, _ := FindClaudeProc(910, cfg)
	f.spool(t, TurnKindPrompt, "nested", func(e *TurnSpoolEntry) { e.Proc, e.Prompt = nested, "nested run" })
	f.spool(t, TurnKindPrompt, "other", func(e *TurnSpoolEntry) { e.Proc, e.Prompt = other, "other pane" })
	f.spool(t, TurnKindPrompt, "own", func(e *TurnSpoolEntry) { e.Proc, e.Prompt = own, "the pane's turn" })
	f.pass("running")
	st := loadTurnConsumerState("default", f.child.ID)
	if len(st.Turns) != 1 || st.Turns[0].ID != "own" {
		t.Fatalf("open turns = %+v, want only the pane's own", st.Turns)
	}
}

// Change 9: rule (a) by the pane: no Claude process left in the pane's tree
// closes an open turn whose PID cannot be checked.
func TestTurnConsumer_PaneRuleClosesTurn(t *testing.T) {
	f := newTCFixture(t)
	withProber(t, procowner.ProcInfo{PID: 100, PPID: 1, StartID: "s"})
	turnPanePID = func(*Instance) (int, error) { return 100, nil }
	// The hook found the Claude's PID record, but the PID is from another
	// namespace: only the pane can tell.
	f.spool(t, TurnKindPrompt, "p1", func(e *TurnSpoolEntry) {
		e.Prompt, e.Proc = "go", ClaudeProc{PID: 4242, Domain: "linux:elsewhere:pid:[1]"}
	})
	f.appendTurn(t, tcPrompt("u1", "p1", "go"), fxAssistantText("a1", "half way"))
	f.pass("waiting")
	got := f.parentTexts(t)
	if len(got) != 1 || !strings.HasPrefix(got[0], "the Claude process ended mid-turn") {
		t.Fatalf("parent = %q, want the process-ended record", got)
	}
}

// A Claude that writes no PID record (the hook found none) is never judged
// gone by the pane's tree; a respawned pane (a restart) still ends its turn.
func TestTurnConsumer_PaneRespawnClosesTurnWithoutPIDRecords(t *testing.T) {
	f := newTCFixture(t)
	withProber(t, procowner.ProcInfo{PID: 100, PPID: 1, StartID: "s"}, procowner.ProcInfo{PID: 101, PPID: 1, StartID: "s"})
	turnPanePID = func(*Instance) (int, error) { return 100, nil }
	f.prompt(t, "p1", "go")
	f.appendTurn(t, tcPrompt("u1", "p1", "go"), fxAssistantText("a1", "half way"))
	f.pass("running")
	f.wait(time.Minute)
	f.pass("running")
	eqTexts(t, "with the same pane and no PID records", f.parentTexts(t))
	turnPanePID = func(*Instance) (int, error) { return 101, nil }
	f.wait(time.Minute)
	f.pass("waiting")
	got := f.parentTexts(t)
	if len(got) != 1 || !strings.HasPrefix(got[0], "the Claude process ended mid-turn") {
		t.Fatalf("parent = %q, want the process-ended record after the respawn", got)
	}
}

// Change 10: an entry with no prompt_id (an older Claude) pairs with the
// prompt record that carries its text; a <command-name> record waits for the
// next record before it counts as a prompt.
func TestTurnConsumer_NoPromptIDFallback(t *testing.T) {
	f := newTCFixture(t)
	f.prompt(t, "", SendEnvelope(f.sib.ID)+"\nport?")
	f.appendTurn(t, fxHuman("u1", SendEnvelope(f.sib.ID)+"\nport?"), fxAssistantText("a1", "8443"))
	f.stop(t, "", "8443", false)
	f.appendTurn(t, fxTurnDuration(0))
	f.pass("waiting")
	eqTexts(t, "sender", f.senderTexts(t), "8443")

	p := &childTurnPass{d: f.d, profile: "default", inst: f.child, byID: f.byID, now: f.now, st: &turnConsumerState{}}
	p.applyRecord(turnRec{Type: "user", UUID: "c1", Text: "<command-name>/model</command-name>"})
	if len(p.st.Turns) != 0 || p.st.PendingCmd == nil {
		t.Fatal("a command record opened a turn before the next record")
	}
	p.applyRecord(turnRec{Type: "user", UUID: "c2", Text: "<local-command-stdout>ok</local-command-stdout>"})
	if len(p.st.Turns) != 0 {
		t.Fatal("a command answered by local output opened a turn")
	}
	p.applyRecord(turnRec{Type: "user", UUID: "c3", Text: "<command-name>/review</command-name>"})
	p.applyRecord(turnRec{Type: "assistant", UUID: "a3", Text: "reviewing"})
	if len(p.st.Turns) != 1 || p.st.Turns[0].ID != "r:c3" {
		t.Fatalf("turns = %+v, want the command the model answered", p.st.Turns)
	}
}

// Change 4: the hook spools a Stop before it decides to block it, so a
// handler that exits early (or is killed) after the spool keeps the edge; the
// blocked marker is its own entry.
func TestTurnSpool_StopBlockedIsSeparateEntry(t *testing.T) {
	reviewTestHome(t, "default")
	if _, err := WriteTurnSpool(TurnSpoolEntry{Kind: TurnKindStop, Instance: "i", PromptID: "p", Text: "t", HasText: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteTurnSpool(TurnSpoolEntry{Kind: TurnKindStopBlocked, Instance: "i", PromptID: "p"}); err != nil {
		t.Fatal(err)
	}
	es := ReadTurnSpool("i")
	if len(es) != 2 || es[0].Kind != TurnKindStop || es[1].Kind != TurnKindStopBlocked || es[0].V != TurnSpoolVersion {
		t.Fatalf("entries = %+v, want stop then stop_blocked, versioned", es)
	}
}

// An unusable PID that is not found falls back to the session rule.
func TestClaudeProc_UsableAndLiveness(t *testing.T) {
	withProber(t, procowner.ProcInfo{PID: 50, StartID: "a"})
	if (ClaudeProc{}).Usable() {
		t.Fatal("a zero PID is usable")
	}
	if (ClaudeProc{PID: 50, Domain: "linux:other:pid:[1]"}).Usable() && localPIDDomain() != "" {
		t.Fatal("a PID from another namespace is usable")
	}
	if got := (ClaudeProc{PID: 50, Start: "b"}).Liveness(); got != claudeProcGone {
		t.Fatalf("a reused PID = %v, want gone", got)
	}
	if got := (ClaudeProc{PID: 51}).Liveness(); got != claudeProcGone {
		t.Fatalf("a missing PID = %v, want gone", got)
	}
	if got := (ClaudeProc{PID: 50, Start: "a"}).Liveness(); got != claudeProcAlive {
		t.Fatalf("the live PID = %v, want alive", got)
	}
}
