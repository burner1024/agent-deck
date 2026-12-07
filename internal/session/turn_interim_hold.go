package session

import (
	"time"

	"github.com/asheshgoplani/agent-deck/internal/tmux"
)

// interimHoldMax bounds how long a turn whose newest text is interim waits
// for its end when no live hook vouches for it (hook-less, or the hook file
// stopped moving): counted from the turn's last write, past it the record
// goes out marked interim, so a turn whose end never shows is still reported.
const interimHoldMax = 30 * time.Minute

// interimHookSlack absorbs the hook file's second-resolution timestamps
// against the transcript record's millisecond ones.
const interimHookSlack = time.Second

// holdInterimTurn reports whether a Claude turn observed at a terminal status
// is still open and must not be recorded yet. The transcript's newest record
// after the prompt is a tool call or result (FinalTextPending): the turn has
// not written its final text. A status read off the pane mid-turn (a long tool
// call outlives the hook fast path) is no turn end. What ends the hold:
//   - a hook event dated after that text which is not "running" (Stop, a
//     permission prompt, an exit);
//   - a dialog on the pane (sub is the interactive menu): it waits on a person,
//     hooks or not;
//   - an error status;
//   - with no running hook, interimHoldMax since the transcript's last write,
//     or at once when the record carries no time.
//
// A running hook holds with no bound: every turn end (Stop, an exit, a dialog)
// moves the hook or the pane, and an interrupt ends the transcript in a user
// record, which is not FinalTextPending.
func holdInterimTurn(inst *Instance, facts TurnFacts, hs *HookStatus, sub Substate, to string, now time.Time) bool {
	if inst == nil || !facts.FinalTextPending || !IsClaudeCompatible(inst.Tool) ||
		normalizeStatusString(to) == string(StatusError) || sub == tmux.SubstateInteractiveMenu {
		return false
	}
	if hookAfterText(hs, facts) {
		return false
	}
	if hs != nil && hs.Status == "running" {
		return true
	}
	if facts.At.IsZero() {
		return false // no record time to bound the hold by, and no live hook
	}
	last := facts.At
	if facts.LastWrite.After(last) {
		last = facts.LastWrite
	}
	return now.Sub(last) < interimHoldMax
}

// hookAfterText reports a non-running hook event received at or after the
// turn's newest text (or tool record, for a turn with no text yet).
func hookAfterText(hs *HookStatus, facts TurnFacts) bool {
	return hs != nil && hs.Status != "" && hs.Status != "running" && !facts.At.IsZero() &&
		!hs.UpdatedAt.Add(interimHookSlack).Before(facts.At)
}

// interimTurnEnded reports that a turn whose newest text is interim has in
// fact ended: the Stop (or an exit) came after that text, so the text is the
// last the turn wrote, not a mid-turn excerpt.
func interimTurnEnded(hs *HookStatus, facts TurnFacts) bool {
	return facts.FinalTextPending && hookAfterText(hs, facts) && (hs.Event == "Stop" || hs.Status == "dead")
}

// claudeTurnStillRunning reports whether a Claude pane read as waiting or idle
// is in fact mid-turn. The hook's last event says running, but it aged past
// the fast-path window (a tool call or a model request longer than that sends
// no hook), so the pane decided; the pane's busy check and its substate
// classifier read the same frame differently (the substate's busy cues reach
// further up the tail than the status line check). The frame GetStatus
// classified (sub, read at subAt) at or after sampledAt reading running keeps the turn running. A
// Stop moves the hook off running, so a finished turn is never held here.
func claudeTurnStillRunning(claude bool, hookStatus string, st Status, sub tmux.Substate, subAt, sampledAt time.Time) bool {
	if !claude || hookStatus != "running" || (st != StatusWaiting && st != StatusIdle) {
		return false
	}
	return sub == tmux.SubstateRunning && !subAt.Before(sampledAt)
}
