package session

import (
	"time"

	"github.com/asheshgoplani/agent-deck/internal/tmux"
)

// interimHoldMax bounds how long a turn whose newest text is interim waits
// for its end. Past it the record goes out marked interim, so a turn whose
// end never shows (a lost Stop hook and no final text) is still reported.
const interimHoldMax = 30 * time.Minute

// interimHookSlack absorbs the hook file's second-resolution timestamps
// against the transcript record's millisecond ones.
const interimHookSlack = time.Second

// holdInterimTurn reports whether a Claude turn observed at a terminal status
// is still open and must not be recorded yet. The transcript's newest text
// precedes a tool call or result (FinalTextPending): the turn has not written
// its final text. A status read off the pane mid-turn (a long tool call
// outlives the hook fast path) is no turn end; only a hook event dated after
// that text which is not "running" (Stop, a permission prompt, an exit) is.
// An error status is never held.
func holdInterimTurn(inst *Instance, facts TurnFacts, hs *HookStatus, to string, now time.Time) bool {
	if inst == nil || !facts.FinalTextPending || !IsClaudeCompatible(inst.Tool) ||
		normalizeStatusString(to) == string(StatusError) {
		return false
	}
	if hs != nil && hs.Status != "" && hs.Status != "running" && !facts.At.IsZero() &&
		!hs.UpdatedAt.Add(interimHookSlack).Before(facts.At) {
		return false
	}
	if facts.At.IsZero() {
		// No record time to bound the hold by: only a live "running" hook holds.
		return hs != nil && hs.Status == "running"
	}
	return now.Sub(facts.At) < interimHoldMax
}

// claudeTurnStillRunning reports whether a Claude pane read as waiting or idle
// is in fact mid-turn. The hook's last event says running, but it aged past
// the fast-path window (a tool call or a model request longer than that sends
// no hook), so the pane decided; the pane's busy check and its substate
// classifier read the same frame differently (the substate's busy cues reach
// further up the tail than the status line check). The frame GetStatus
// classified at or after sampledAt reading running keeps the turn running. A
// Stop moves the hook off running, so a finished turn is never held here.
func claudeTurnStillRunning(claude bool, hookStatus string, st Status, ts *tmux.Session, sampledAt time.Time) bool {
	if !claude || hookStatus != "running" || ts == nil || (st != StatusWaiting && st != StatusIdle) {
		return false
	}
	return ts.CachedSubstate() == tmux.SubstateRunning && !ts.CachedSubstateAt().Before(sampledAt)
}
