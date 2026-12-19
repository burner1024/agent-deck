package session

import (
	"time"

	"github.com/asheshgoplani/agent-deck/internal/tmux"
)

// interimHoldQuiet bounds every hold: a turn held mid-turn with no sign of
// life (a record, a transcript write, a hook event, pane output) for this
// long is released and reported, marked mid-turn. A live Claude redraws its
// busy frame every second, so the bound only ends a turn whose process is
// gone or hung (killed, crashed, a lost Stop or SessionEnd hook).
var interimHoldQuiet = 5 * time.Minute

// interimHookSlack absorbs the hook file's second-resolution timestamps
// against the transcript record's millisecond ones.
const interimHookSlack = time.Second

// holdInterimTurn reports whether a Claude turn observed at a terminal status
// is still open and must not be recorded yet. The transcript's newest record
// after the prompt is a tool call or result (FinalTextPending): the turn has
// not written its final text. A status read off the pane mid-turn (a long tool
// call outlives the hook fast path) is no turn end. What ends the hold:
//   - a hook event dated after that text which is not "running" (a permission
//     prompt, an exit); a Stop once the transcript has been quiet for the
//     flush-race window after it (the Stop can outrun the final text's flush);
//   - an interrupt (Esc) in the transcript, a dialog on the pane, an error
//     status;
//   - interimHoldQuiet with no sign of life; a turn with no record time is
//     held only while a running hook vouches for it.
//
// paneActive (when the pane last had output) is read only when the records
// and the hook are older than the bound.
func holdInterimTurn(inst *Instance, facts TurnFacts, hs *HookStatus, sub Substate, paneActive func() time.Time, to string, now time.Time) bool {
	if inst == nil || !facts.FinalTextPending || facts.Interrupted || !IsClaudeCompatible(inst.Tool) ||
		normalizeStatusString(to) == string(StatusError) || sub == tmux.SubstateInteractiveMenu {
		return false
	}
	if hookAfterText(hs, facts) {
		if hs.Event == "Stop" {
			return now.Sub(latestOf(facts.LastWrite, hs.UpdatedAt)) < turnFlushRaceWindow
		}
		return false
	}
	running := hs != nil && hs.Status == "running"
	if facts.At.IsZero() && !running {
		return false // no record time to bound the hold by, and no live hook
	}
	last := latestOf(facts.At, facts.LastWrite)
	if running {
		last = latestOf(last, hs.UpdatedAt)
	}
	if now.Sub(last) < interimHoldQuiet {
		return true
	}
	return now.Sub(paneActive()) < interimHoldQuiet
}

// latestOf returns the latest of ts (zero when all are zero).
func latestOf(ts ...time.Time) time.Time {
	var last time.Time
	for _, t := range ts {
		if t.After(last) {
			last = t
		}
	}
	return last
}

// hookAfterText reports a non-running hook event received at or after the
// turn's newest text (or tool record, for a turn with no text yet).
func hookAfterText(hs *HookStatus, facts TurnFacts) bool {
	return hs != nil && hs.Status != "" && hs.Status != "running" && !facts.At.IsZero() &&
		!hs.UpdatedAt.Add(interimHookSlack).Before(facts.At)
}

// interimTurnEnded reports that a turn whose newest text is interim has in
// fact ended: an interrupt, or the Stop (or an exit) came after that text and
// the hold waited out the flush race, so the text is the last the turn wrote.
func interimTurnEnded(hs *HookStatus, facts TurnFacts) bool {
	if !facts.FinalTextPending {
		return false
	}
	return facts.Interrupted || (hookAfterText(hs, facts) && (hs.Event == "Stop" || hs.Status == "dead"))
}

// claudeTurnStillRunning reports whether a Claude pane read as waiting or idle
// is in fact mid-turn. The hook's last event says running, but it aged past
// the fast-path window (a tool call or a model request longer than that sends
// no hook), so the pane decided; the pane's busy check and its substate
// classifier read the same frame differently (the substate's busy cues reach
// further up the tail than the status line check). The frame GetStatus
// classified (sub, read at subAt) at or after sampledAt reading running keeps the turn running. A
// Stop moves the hook off running, so a finished turn is never held here.
//
// The frame must also be live: a busy Claude redraws its spinner and timer
// every second, so pane output older than claudeBusyQuiet means a frozen frame
// (the process was killed and its last screen stayed up) and the turn is not
// kept running. paneActive is read only when the rest holds.
func claudeTurnStillRunning(claude bool, hookStatus string, st Status, sub tmux.Substate, subAt, sampledAt time.Time, paneActive func() time.Time) bool {
	if !claude || hookStatus != "running" || (st != StatusWaiting && st != StatusIdle) ||
		sub != tmux.SubstateRunning || subAt.Before(sampledAt) {
		return false
	}
	active := paneActive()
	return !active.IsZero() && sampledAt.Sub(active) < claudeBusyQuiet
}

// claudeBusyQuiet is the longest a busy Claude frame goes without output.
var claudeBusyQuiet = time.Minute

// paneLastOutput is when the tmux window last had output, zero when unknown.
func paneLastOutput(ts *tmux.Session) time.Time {
	if ts == nil {
		return time.Time{}
	}
	at, err := ts.GetWindowActivity()
	if err != nil || at <= 0 {
		return time.Time{}
	}
	return time.Unix(at, 0)
}
