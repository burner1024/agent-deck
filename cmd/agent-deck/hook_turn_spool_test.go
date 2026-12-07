package main

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/session"
)

// The turn spool's producer: every Claude turn edge is spooled for the turn
// consumer whatever the comms ledger says, only from a pane launched as
// Claude, before any early return of the handler.

func turnSpoolHookEnv(t *testing.T, instance, tool string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	notABackgroundWorker(t)
	t.Setenv("AGENTDECK_INSTANCE_ID", instance)
	t.Setenv("AGENTDECK_TOOL", tool)
	t.Setenv(session.StopHookSyncMarkerEnv, "1")
	t.Cleanup(session.SetCommsLedgerForTest(false))
}

func turnKinds(es []session.TurnSpoolEntry) []string {
	out := make([]string, 0, len(es))
	for _, e := range es {
		out = append(out, e.Kind)
	}
	return out
}

func TestHookTurnSpool_ClaudeEdgesWithLedgerOff(t *testing.T) {
	turnSpoolHookEnv(t, "inst-ts", "claude")
	runHookHandlerWith(t, `{"session_id":"s1","cwd":"/tmp","hook_event_name":"UserPromptSubmit","prompt_id":"p-1","prompt":"[agent-deck from:conductor-1] build it"}`)
	runHookHandlerWith(t, `{"session_id":"s1","cwd":"/tmp","hook_event_name":"Stop","prompt_id":"p-1","stop_hook_active":false,"last_assistant_message":"built"}`)
	es := session.ReadTurnSpool("inst-ts")
	if len(es) != 2 {
		t.Fatalf("entries = %v, want prompt and stop", turnKinds(es))
	}
	prompt, stop := es[0], es[1]
	if prompt.Kind != session.TurnKindPrompt || prompt.PromptID != "p-1" || prompt.Sender != "conductor-1" || prompt.SessionID != "s1" {
		t.Fatalf("prompt entry = %+v", prompt)
	}
	if stop.Kind != session.TurnKindStop || stop.PromptID != "p-1" || stop.Text != "built" || !stop.HasText || !stop.Sync || stop.V != session.TurnSpoolVersion {
		t.Fatalf("stop entry = %+v", stop)
	}
}

func TestHookTurnSpool_OnlyAClaudePaneSpools(t *testing.T) {
	turnSpoolHookEnv(t, "inst-gem", "gemini")
	runHookHandlerWith(t, `{"session_id":"s1","cwd":"/tmp","hook_event_name":"SessionEnd"}`)
	runHookHandlerWith(t, `{"session_id":"s1","cwd":"/tmp","hook_event_name":"Stop","last_assistant_message":"x"}`)
	if es := session.ReadTurnSpool("inst-gem"); len(es) != 0 {
		t.Fatalf("a non-Claude pane spooled %v", turnKinds(es))
	}
}

// A hook whose project directory is gone returns early; its turn edge is
// still spooled, or the turn would never end for its sender.
func TestHookTurnSpool_SpoolsBeforeMissingProjectDirReturn(t *testing.T) {
	turnSpoolHookEnv(t, "inst-gone", "claude")
	missing := filepath.Join(t.TempDir(), "renamed-away")
	runHookHandlerWith(t, `{"session_id":"s1","cwd":"`+missing+`","hook_event_name":"Stop","prompt_id":"p-2","last_assistant_message":"done"}`)
	es := session.ReadTurnSpool("inst-gone")
	if len(es) != 1 || es[0].Kind != session.TurnKindStop || es[0].Text != "done" {
		t.Fatalf("entries = %+v, want the Stop", es)
	}
}

func TestHookTurnSpool_StopFailureCarriesTheError(t *testing.T) {
	turnSpoolHookEnv(t, "inst-fail", "claude")
	runHookHandlerWith(t, `{"session_id":"s1","cwd":"/tmp","hook_event_name":"StopFailure","prompt_id":"p-3","error":"unknown","last_assistant_message":"API Error: 400 rejected"}`)
	es := session.ReadTurnSpool("inst-fail")
	if len(es) != 1 || es[0].Kind != session.TurnKindStopFailure || es[0].Text != "API Error: 400 rejected" || es[0].PromptID != "p-3" {
		t.Fatalf("entries = %+v, want one stop_failure with the message", es)
	}
}

// The handler's own inbox drain blocks the Stop: the Stop is spooled first,
// then a separate stop_blocked entry.
func TestHookTurnSpool_InboxDrainBlockAddsStopBlocked(t *testing.T) {
	turnSpoolHookEnv(t, "inst-blk", "claude")
	ev := session.TransitionNotificationEvent{ChildSessionID: "kid", ChildTitle: "kid", ToStatus: "waiting",
		Tier: session.TurnTierUrgent, Text: "finished", Timestamp: time.Now()}
	if err := session.CommitToInbox("inst-blk", ev); err != nil {
		t.Fatalf("CommitToInbox: %v", err)
	}
	runHookHandlerWith(t, `{"session_id":"s1","cwd":"/tmp","hook_event_name":"Stop","prompt_id":"p-4","stop_hook_active":false,"last_assistant_message":"answer"}`)
	es := session.ReadTurnSpool("inst-blk")
	if got := turnKinds(es); len(got) != 2 || got[0] != session.TurnKindStop || got[1] != session.TurnKindStopBlocked {
		t.Fatalf("entries = %v, want stop then stop_blocked", got)
	}
	if es[1].PromptID != "p-4" {
		t.Fatalf("stop_blocked prompt id = %q", es[1].PromptID)
	}
}
