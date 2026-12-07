package main

import (
	"encoding/json"
	"log/slog"
	"os"
	"strings"

	"github.com/asheshgoplani/agent-deck/internal/session"
)

// The turn consumer's producer side (internal/session/turn_spool.go). Every
// Claude hook event that opens, ends or pauses a turn is spooled for the
// notify daemon, whatever the comms ledger switch says. Only a pane whose
// launch said Claude (AGENTDECK_TOOL) spools: another harness pointed at
// this handler (Gemini's SessionEnd, Codex's Stop) is never a Claude turn.

// turnSpoolKind maps a Claude hook event to its turn spool kind ("" for none).
func turnSpoolKind(p hookPayload) string {
	if isKimiHookPayload(p) || rawString(p.TurnID) != "" || p.ConversationID != "" {
		return "" // Kimi, Codex (turn_id) and Cursor (conversation_id) payloads
	}
	switch normalizeHookEventKey(p.HookEventName) {
	case "userpromptsubmit":
		return session.TurnKindPrompt
	case "stop":
		return session.TurnKindStop
	case "stopfailure":
		return session.TurnKindStopFailure
	case "sessionend":
		return session.TurnKindSessionEnd
	case "permissionrequest":
		return session.TurnKindAttention
	case "notification":
		var matcher string
		if json.Unmarshal(p.Matcher, &matcher) == nil && matcher == "elicitation_dialog" {
			return session.TurnKindAttention
		}
	}
	return ""
}

// spoolTurnFromHook writes the event's turn spool entry and returns the
// Claude process it found (for a later stop_blocked entry). A failure is
// logged; the hook never fails for it.
func spoolTurnFromHook(instanceID string, p hookPayload) session.ClaudeProc {
	kind := turnSpoolKind(p)
	if kind == "" || !session.IsClaudeCompatible(strings.TrimSpace(os.Getenv("AGENTDECK_TOOL"))) {
		return session.ClaudeProc{}
	}
	proc, _ := session.FindClaudeProc(os.Getppid(), session.ClaudeConfigDirForHook())
	e := turnSpoolEntryBase(instanceID, p, kind, proc)
	switch kind {
	case session.TurnKindPrompt:
		e.Prompt = rawString(p.Prompt)
		e.Sender = session.PromptSender(e.Prompt)
	case session.TurnKindStop:
		e.HasText = len(p.LastAssistantMessage) > 0 && string(p.LastAssistantMessage) != "null"
		e.Text = rawString(p.LastAssistantMessage)
		e.StopHookActive = p.StopHookActive != nil && *p.StopHookActive
		e.Sync = stopHookDrainEnabled(getClaudeConfigDirForHooks())
	case session.TurnKindStopFailure:
		e.Text = strings.TrimSpace(rawString(p.LastAssistantMessage))
		if e.Text == "" {
			e.Text = strings.TrimSpace(rawString(p.Error))
		}
		e.HasText = e.Text != ""
	case session.TurnKindAttention:
		e.ToolName = rawString(p.ToolName)
		if len(p.ToolInput) > 0 {
			e.ToolInput = string(p.ToolInput)
		}
	}
	if _, err := session.WriteTurnSpool(e); err != nil {
		hookHandlerLog.Warn("turn_spool_write_failed",
			slog.String("instance", instanceID), slog.String("event", p.HookEventName), slog.String("error", err.Error()))
	}
	return proc
}

// spoolTurnStopBlocked records that this handler blocked the Stop it just
// spooled (its inbox drain): the turn ends for its senders there.
func spoolTurnStopBlocked(instanceID string, p hookPayload, proc session.ClaudeProc) {
	if turnSpoolKind(p) != session.TurnKindStop || !session.IsClaudeCompatible(strings.TrimSpace(os.Getenv("AGENTDECK_TOOL"))) {
		return
	}
	if _, err := session.WriteTurnSpool(turnSpoolEntryBase(instanceID, p, session.TurnKindStopBlocked, proc)); err != nil {
		hookHandlerLog.Warn("turn_spool_write_failed",
			slog.String("instance", instanceID), slog.String("event", "stop_blocked"), slog.String("error", err.Error()))
	}
}

func turnSpoolEntryBase(instanceID string, p hookPayload, kind string, proc session.ClaudeProc) session.TurnSpoolEntry {
	e := session.TurnSpoolEntry{
		Kind: kind, Instance: instanceID, SessionID: strings.TrimSpace(p.SessionID),
		PromptID: strings.TrimSpace(rawString(p.PromptID)), Proc: proc, Size: -1,
	}
	if clean, ok := session.ValidateTranscriptPath(rawString(p.TranscriptPath)); ok {
		e.Transcript = clean
		if info, err := os.Stat(clean); err == nil {
			e.Size = info.Size()
		}
	}
	return e
}
