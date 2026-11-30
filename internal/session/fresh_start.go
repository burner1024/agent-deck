package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/asheshgoplani/agent-deck/internal/shellwords"
	"github.com/asheshgoplani/agent-deck/internal/tmux"
)

// A fresh Claude or Codex start (`launch`, `session start`) can reach its empty
// prompt before its kickoff turn is observed. With no transcript yet, that edge took
// emitTurn's legacy branch and reached the parent as urgent: its Stop hook
// blocked on "<child>: idle" and a conductor woke for nothing (#2954). It is
// the twin of a restart's boot (#2792, restart_resume.go).
//
// The start leaves a token in runtime/fresh-start/<id>.json, written just
// before the spawn and removed if the spawn fails, for a command that starts
// a new conversation through a local configured executable, with hooks
// installed and no command template wrapper. Any other start removes a stale one. A
// resuming restart leaves none (its boot is the restart token's); RestartFresh
// starts a new conversation through Start and gets one. The daemon then
// turns the child's arrival at its empty prompt with no turn since the start
// (turn_seq unchanged, #3012) into one info line. The line has its own
// identity in the inbox, so a second sighting, on another path or after a
// daemon restart, folds into it. A pane that shows nothing recognisable yet,
// or a prompt reached before a hook event since the start shows that this
// process's hooks fire, is judged again next poll, until the boot timeout. A
// menu, a login or model error is delivered as before. An error or a turn
// spends the token silently, and nothing else does before
// restartTokenOrphanAge: a child launched with no kickoff and acknowledged
// later (waiting -> idle at the same prompt) is still at its boot. That long
// life is why the token needs Claude's hooks installed in its config dir:
// with them every turn bumps the instance's turn_seq, kept by the hook
// handler under the status lock whatever [health] says and in <id>.turnseq
// as well as the hook file, so a /clear, a compaction, an inherited claude -p
// or the TUI removing the hook file on attach-return cannot hide it. A token
// an older binary wrote, with no turn_seq, is judged by the rules before it
// (freshStartTurnSeenLegacy) until it is spent or ages out.
//
// A fresh Codex start gets a token too, when its turns reach this host: local,
// run by a plain launcher, the agent-deck notify hook installed in its
// CODEX_HOME (codexTurnsObservable). Codex has no turn_seq and no boot hook, so
// the token keeps the hook file's Codex turn identity, which notify changes at
// every turn end and Codex's own hooks at every turn start; and Codex's pane
// has no empty-prompt reading, so any recognisable non-menu, non-error pane
// at waiting or idle with that identity unchanged is the boot. The boot
// itself reads running first, so a run the daemon saw before the boot proves
// nothing: the first boot verdict stamps the token (BootAt), and a run seen
// after it is the first turn leaving that prompt, news even if its notify
// was dropped.
//
// A start that carries the child's first prompt (launch -m, -message-file, a
// queued or no-wait start, a prompt embedded in Codex's command line) marks
// its token Kickoff. Its arrival at the prompt before that turn is not even an
// info line: the parent asked for the turn and hears of it when it ends, so
// the edge is dropped and the token kept until the turn shows.

// freshStartDir holds the tokens under the runtime data dir.
const freshStartDir = "fresh-start"

type freshStartToken struct {
	At time.Time `json:"at"`
	// SessionID is the conversation the start runs (freshStartTurnSeen).
	SessionID string `json:"session_id,omitempty"`
	// TurnSeq is the hook file's turn_seq at the start (#3012): any other
	// count since is a turn (a higher one) or the hook file recreated (a
	// lower one), and either way something happened. Nil on a token written
	// before the judge read it: one at 0 left the field out.
	TurnSeq *uint64 `json:"turn_seq,omitempty"`
	// Codex is the hook file's Codex turn identity at the start, for a Codex
	// child (codexTurnsObservable).
	Codex *freshStartCodexTurn `json:"codex,omitempty"`
	// OpenCode records a message or execution identity, not stream liveness.
	OpenCode *freshStartOpenCodeTurn `json:"opencode,omitempty"`
	// Kickoff reports that the start carries the child's first prompt: its
	// boot is dropped, not reported as an info line.
	Kickoff bool `json:"kickoff,omitempty"`
	// BootAt is when the daemon first judged the child at its boot prompt.
	BootAt time.Time `json:"boot_at,omitzero"`
}

// freshStartCodexTurn is the Codex turn identity the hook file holds: the
// start and completion sequences of Codex's hooks and the generations notify
// and those hooks stamp. Any change is a turn.
type freshStartCodexTurn struct {
	StartedSequence     uint64 `json:"started_sequence"`
	CompletedSequence   uint64 `json:"completed_sequence"`
	StartedGeneration   string `json:"started_generation"`
	CompletedGeneration string `json:"completed_generation"`
}

func readFreshStartCodexTurn(id string) freshStartCodexTurn {
	hs := readHookStatusFile(id)
	if hs == nil {
		return freshStartCodexTurn{}
	}
	return freshStartCodexTurn{
		StartedSequence:     hs.CodexStartedSequence,
		CompletedSequence:   hs.CodexCompletedSequence,
		StartedGeneration:   hs.CodexStartedGeneration,
		CompletedGeneration: hs.CodexCompletedGeneration,
	}
}

// codexFreshStartObservable accepts the binary or its configured executable and known switches
// that cannot supply a prompt or resume a conversation. Uncertain arguments
// stay on the news path rather than risk hiding a completed turn.
func codexFreshStartObservable(command string) bool {
	words, ok := shellwords.Split(command)
	if !ok || len(words) == 0 {
		return false
	}
	if filepath.Base(words[0]) != "codex" {
		configured := GetCodexCommand()
		launcher, valid := shellwords.Split(configured)
		if !valid || len(launcher) != 1 || launcher[0] != words[0] ||
			isShellEnvAssignment(launcher[0]) || strings.ContainsAny(configured, ";&|<>$`()\n\r") {
			return false
		}
	}
	for _, word := range words[1:] {
		switch word {
		case "--dangerously-bypass-approvals-and-sandbox", "--yolo", "--full-auto":
		default:
			return false
		}
	}
	return true
}

// codexTurnsObservable reports whether every turn end of i's Codex process
// reaches i's hook file: a Codex child not over SSH or in a sandbox, whose
// wrapper, if any, only appends known switches (codexWrapperObservable), with
// the agent-deck notify hook in the config.toml of the CODEX_HOME it runs
// under.
func codexTurnsObservable(i *Instance) bool {
	if !IsCodexCompatible(i.Tool) || i.SSHHost != "" || i.IsSandboxed() || !codexWrapperObservable(i) {
		return false
	}
	home := i.ResolvedCodexHome()
	return home != "" && codexNotifyInstalled(filepath.Join(home, "config.toml"))
}

// codexWrapperObservable accepts no wrapper, or one that only appends those
// switches to the command: `launch -cmd 'codex --yolo'` keeps "{command} --yolo".
// Any other wrapper may run Codex elsewhere or give it a prompt.
func codexWrapperObservable(i *Instance) bool {
	wrapper := i.Wrapper
	if wrapper == "" {
		if toolDef := GetToolDef(i.Tool); toolDef != nil {
			wrapper = toolDef.Wrapper
		}
	}
	wrapper = strings.TrimSpace(wrapper)
	if wrapper == "" {
		return true
	}
	rest, ok := strings.CutPrefix(wrapper, wrapperPlaceholder)
	if !ok || (rest != "" && rest[0] != ' ') {
		return false
	}
	return codexFreshStartObservable("codex" + rest)
}

// codexNotifyInstalled reports whether the Codex config at path runs
// `agent-deck codex-notify` as its notify program, the shape
// `agent-deck codex-hooks install` writes.
func codexNotifyInstalled(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var cfg struct {
		Notify []string `toml:"notify"`
	}
	if _, err := toml.Decode(string(data), &cfg); err != nil {
		return false
	}
	return len(cfg.Notify) == 2 && cfg.Notify[0] == "agent-deck" && cfg.Notify[1] == "codex-notify"
}

// freshStartObservable reports whether claudeCmd runs the claude binary itself
// (bare or a path), with no alias (#1822 F3, e.g. cdw) or inline env before
// it, which may pick a config dir the transcript lookup and hooks do not see.
// The restart token asks it too, before it records turn_seq.
func freshStartObservable(claudeCmd string) bool {
	fields := strings.Fields(claudeCmd)
	return len(fields) > 0 && !isShellEnvAssignment(fields[0]) && isClaudeCommand(claudeCmd)
}

// freshStartExecutable accepts a configured executable without arguments or
// shell expressions. Its name cannot prove that hooks fire: the fresh-start
// judge waits for that process's hook evidence and releases news at the bound.
func freshStartExecutable(command string) bool {
	if strings.ContainsAny(command, ";&|<>$`()\n\r") {
		return false
	}
	words, ok := shellwords.Split(command)
	return ok && len(words) == 1 && words[0] != "" && !strings.HasPrefix(words[0], "-") && !isShellEnvAssignment(words[0])
}

func freshStartCommandObservable(command string) bool {
	return freshStartObservable(command) || freshStartExecutable(command)
}

// noteFreshStart writes i's token before the spawn when the command just built
// starts a new conversation (launchesFresh, consumed here) whose turns this
// host sees (claudeTurnSeqObservable, codexTurnsObservable, a local
// OpenCode). Otherwise it removes a stale one. A kickoff marked for this
// start (kickoffPending) is consumed here too.
func noteFreshStart(i *Instance, now time.Time) {
	fresh := i.launchesFresh.Swap(false)
	kickoff := i.kickoffPending.Swap(false)
	clearFreshStartToken(i.ID)
	if !fresh {
		return
	}
	switch {
	case IsCodexCompatible(i.Tool) && codexTurnsObservable(i):
		turn := readFreshStartCodexTurn(i.ID)
		writeTokenFile(freshStartDir, i.ID, ".json", freshStartToken{At: now, Codex: &turn, Kickoff: kickoff})
	case i.Tool == "opencode" && !i.notLocal() && !i.hasEffectiveWrapper():
		previous := readOpenCodeTurn(i.ID)
		writeTokenFile(openCodeTurnDir, i.ID, ".json", openCodeTurnObservation{At: now, TurnID: previous.TurnID})
		writeTokenFile(freshStartDir, i.ID, ".json", freshStartToken{At: now, OpenCode: &freshStartOpenCodeTurn{TurnID: previous.TurnID}, Kickoff: kickoff})
	case IsClaudeCompatible(i.Tool) && claudeTurnSeqObservable(i):
		seq := readHookTurnSeq(i.ID)
		writeTokenFile(freshStartDir, i.ID, ".json", freshStartToken{At: now, SessionID: i.ClaudeSessionID, TurnSeq: &seq, Kickoff: kickoff})
	}
}

// MarkKickoffPending records that the next spawn's start carries the child's
// first prompt, delivered at or after the start (StartWithMessage, or a
// `launch --no-wait` that types it after Start). noteFreshStart consumes it.
func (i *Instance) MarkKickoffPending() {
	i.kickoffPending.Store(true)
}

// claudeTurnSeqObservable reports whether every turn of i's Claude process
// bumps the instance's turn_seq (#3012): a Claude child not over SSH, in a
// sandbox or behind a wrapper, with Claude's hooks on and installed, without
// drift, in the config dir its spawn runs under. A config that does not load
// counts as not. The fresh-start and restart tokens record turn_seq only then.
func claudeTurnSeqObservable(i *Instance) bool {
	if !IsClaudeCompatible(i.Tool) || i.notLocal() || i.hasEffectiveWrapper() {
		return false
	}
	if cfg, err := LoadUserConfig(); err != nil || (cfg != nil && !cfg.Claude.GetHooksEnabled()) {
		return false
	}
	// The dir the spawn runs under: the ambient one when the builder left
	// CLAUDE_CONFIG_DIR to the command (#1822 F3), else what it exported.
	dir, _ := SpawnClaudeConfigDirForInstance(i)
	if i.configDirLeftToCommand {
		if dir = AmbientClaudeConfigDir(); dir == "" {
			home, _ := os.UserHomeDir()
			dir = filepath.Join(home, ".claude")
		}
	}
	return CheckClaudeHooksInstalled(dir)
}

func readFreshStartToken(id string) (freshStartToken, bool) {
	var tok freshStartToken
	path, err := runtimeTokenPath(freshStartDir, id, ".json")
	if err != nil {
		return tok, false
	}
	data, err := os.ReadFile(path)
	return tok, err == nil && json.Unmarshal(data, &tok) == nil && !tok.At.IsZero()
}

func clearFreshStartToken(id string) {
	if path, err := runtimeTokenPath(freshStartDir, id, ".json"); err == nil {
		_ = os.Remove(path)
	}
}

// spendFreshStartToken removes tok, and only tok: a start that wrote a newer
// token since it was read keeps its own.
func spendFreshStartToken(id string, tok freshStartToken) {
	if cur, ok := readFreshStartToken(id); ok && cur.At.Equal(tok.At) {
		clearFreshStartToken(id)
	}
}

// hookEventSince reports whether the hook file holds an event stamped at or
// after the start (whole seconds, the file's resolution, when it carries no
// ReceivedAt).
func hookEventSince(hs *HookStatus, tok freshStartToken) bool {
	if hs == nil || strings.TrimSpace(hs.Event) == "" {
		return false
	}
	if !hs.ReceivedAt.IsZero() {
		return !hs.ReceivedAt.Before(tok.At)
	}
	return !hs.UpdatedAt.Before(tok.At.Truncate(time.Second))
}

// freshStartTurnSeen reports a turn since the start: the hook file's
// turn_seq is not the token's (higher: a turn; lower: the hook file was
// recreated, so something happened), or the conversation moved. A Codex or
// OpenCode token compares that tool's turn identity instead. A token with
// none of them is judged by freshStartTurnSeenLegacy.
func freshStartTurnSeen(inst *Instance, tok freshStartToken) bool {
	if tok.Codex != nil {
		return readFreshStartCodexTurn(inst.ID) != *tok.Codex
	}
	if tok.OpenCode != nil {
		obs := readOpenCodeTurn(inst.ID)
		return obs.At.Equal(tok.At) && (obs.Ran || obs.TurnID != tok.OpenCode.TurnID)
	}
	if tok.TurnSeq == nil {
		return freshStartTurnSeenLegacy(inst, tok)
	}
	return readHookTurnSeq(inst.ID) != *tok.TurnSeq || freshStartConversationMoved(inst, tok, restartHookStatus(inst.ID))
}

// freshStartConversationMoved reports a conversation other than the start's:
// the instance saved on another one, or a SessionStart since the start of
// another one in the hook file (a /clear, even with no turn before it). An id
// the row or the file does not have yet is no other conversation.
func freshStartConversationMoved(inst *Instance, tok freshStartToken, hs *HookStatus) bool {
	if tok.SessionID == "" {
		return false
	}
	if inst.ClaudeSessionID != "" && inst.ClaudeSessionID != tok.SessionID {
		return true
	}
	return hookEventSince(hs, tok) && strings.EqualFold(strings.TrimSpace(hs.Event), "SessionStart") && hs.SessionID != "" && hs.SessionID != tok.SessionID
}

// freshStartTurnSeenLegacy is freshStartTurnSeen for a token an older binary
// wrote, with no turn_seq: it rebuilds the answer from a user or assistant
// record in the transcript, or a hook event since the start other than the
// process's own SessionStart and SessionEnd, in the hook file or its history.
// The hook file keeps only the last event, so a turn then a /clear (or a
// claude -p that inherited the instance id) leaves just a SessionStart and a
// new, empty transcript: a moved conversation counts too, as does a second
// SessionStart in the history. With no history since the start (off, or the
// hooks never fired) turns may go unseen: past the boot timeout it counts as
// one, so the token is spent as before. It goes with the last such token.
func freshStartTurnSeenLegacy(inst *Instance, tok freshStartToken) bool {
	hs := restartHookStatus(inst.ID)
	if freshStartConversationMoved(inst, tok, hs) {
		return true
	}
	if path := inst.GetJSONLPath(); path != "" {
		if _, err := os.Stat(path); err == nil && !noTurnSince(path, 0) {
			return true
		}
	}
	if hookEventSince(hs, tok) && !hookSessionEnd(hs) && !strings.EqualFold(strings.TrimSpace(hs.Event), "SessionStart") {
		return true
	}
	turn, seen := hookHistoryTurnSince(inst.ID, tok.At)
	return turn || (!seen && time.Since(tok.At) > restartBootTimeout())
}

// freshStartHooksSeen reports whether a turn of this process would show right
// now: its hooks have fired since the start (an event in the hook file other
// than a SessionEnd, which may be an older process's; or a SessionStart in the
// hook event history, which that late SessionEnd can land over in the file).
// For a token with no turn_seq the transcript path resolving counts too, as
// the legacy judge reads the transcript.
func freshStartHooksSeen(inst *Instance, tok freshStartToken) bool {
	if tok.TurnSeq == nil && inst.GetJSONLPath() != "" {
		return true
	}
	hs := restartHookStatus(inst.ID)
	return (hookEventSince(hs, tok) && !hookSessionEnd(hs)) || restartSessionStartSince(inst.ID, tok.At)
}

// freshStartVerdict is what a flip is against the child's fresh-start token.
type freshStartVerdict int

const (
	freshStartNews   freshStartVerdict = iota // deliver as before
	freshStartBoot                            // at its empty prompt with no turn: the info line
	freshStartNotYet                          // not provably the boot yet: judged again next poll
)

// judgeFreshStart decides a flip of inst to `to` at ts against its token.
// substate is what the pass cached for the pane; with nothing cached (the TUI
// owns the statuses, or the pane read recognised nothing) the pane is read.
// SessionStart reads as waiting before Claude draws its input box, so a pane
// that still shows nothing is not yet the boot. Nor is the empty prompt until
// a turn would be seen right now (freshStartHooksSeen): otherwise a kickoff
// run whose hooks never fire would come back to the prompt with turn_seq
// unchanged, looking like the boot. The boot timeout
// bounds both waits: past it the empty prompt or an unrecognised pane spends
// the token and is news, so a later prompt adds no line after it.
//
// A Codex token reads its pane once: Codex draws no empty-prompt cue, so
// nothing cached or a pane the classifier recognises nothing in is the boot,
// and a menu or an error banner is news. A run the daemon saw after the boot
// verdict (codexRanSinceBoot) is a turn even with the identity unchanged.
func (d *TransitionDaemon) judgeFreshStart(profile string, inst *Instance, to string, ts time.Time, substate string) (freshStartToken, freshStartVerdict) {
	tok, ok := readFreshStartToken(inst.ID)
	if !ok || ts.Before(tok.At.Truncate(time.Second)) {
		return tok, freshStartNews
	}
	st := normalizeStatusString(to)
	if st == string(StatusError) || freshStartTurnSeen(inst, tok) || d.codexRanSinceBoot(profile, inst.ID, tok) {
		spendFreshStartToken(inst.ID, tok)
		return tok, freshStartNews
	}
	if st != string(StatusWaiting) && st != string(StatusIdle) {
		return tok, freshStartNews
	}
	if substate == string(tmux.SubstateNone) {
		substate = restartPaneSubstate(inst)
	}
	expired := time.Since(tok.At) > restartBootTimeout()
	if tok.OpenCode != nil {
		obs := readOpenCodeTurn(inst.ID)
		// A newly spawned TUI can show idle before its event server binds.
		// Give the first observation a bounded chance to establish boot.
		if obs.ObservedAt.IsZero() || obs.ObservedAt.Before(tok.At) || (!obs.Ready && obs.Stream == "") {
			if time.Since(tok.At) < openCodeInitialObservationGrace {
				return tok, freshStartNotYet
			}
			spendFreshStartToken(inst.ID, tok)
			return tok, freshStartNews
		}
		if expired || (!obs.Ready && time.Since(tok.At) >= openCodeInitialObservationGrace) {
			spendFreshStartToken(inst.ID, tok)
			return tok, freshStartNews
		}
		if tmux.Substate(substate) == tmux.SubstateIdleAtEmptyPrompt {
			if obs.At.Equal(tok.At) && obs.Ready && time.Since(obs.ObservedAt) < opencodeSSEFreshnessWindow {
				return tok, freshStartBoot
			}
			return tok, freshStartNotYet
		}
	}
	if tok.Codex != nil {
		switch tmux.Substate(substate) {
		case tmux.SubstateNone, tmux.SubstateIdleAtEmptyPrompt:
			if expired {
				spendFreshStartToken(inst.ID, tok)
				return tok, freshStartNews
			}
			return tok, freshStartBoot
		}
		return tok, freshStartNews
	}
	switch tmux.Substate(substate) {
	case tmux.SubstateIdleAtEmptyPrompt:
		if freshStartHooksSeen(inst, tok) {
			return tok, freshStartBoot
		}
		if expired {
			spendFreshStartToken(inst.ID, tok)
			return tok, freshStartNews
		}
		return tok, freshStartNotYet
	case tmux.SubstateNone:
		if expired {
			spendFreshStartToken(inst.ID, tok)
			return tok, freshStartNews
		}
		return tok, freshStartNotYet
	}
	return tok, freshStartNews
}

// codexRanSinceBoot reports a Codex run the daemon saw after tok's boot
// verdict: the child left its boot prompt, so the turn it ran is news. Before
// the boot verdict a run is the boot's own and proves nothing.
func (d *TransitionDaemon) codexRanSinceBoot(profile, id string, tok freshStartToken) bool {
	if tok.Codex == nil || tok.BootAt.IsZero() {
		return false
	}
	tr := d.codexTrack(profile, id, false)
	return tr != nil && tr.lastRunning.After(tok.BootAt)
}

// markFreshStartBoot stamps tok's first boot verdict at at, the pass that saw
// the child at its prompt, unless a newer start replaced tok since it was read.
func markFreshStartBoot(id string, tok freshStartToken, at time.Time) {
	if !tok.BootAt.IsZero() {
		return
	}
	if cur, ok := readFreshStartToken(id); ok && cur.At.Equal(tok.At) && cur.BootAt.IsZero() {
		cur.BootAt = at
		writeTokenFile(freshStartDir, id, ".json", cur)
	}
}

// emitFreshStartBoot is emitTurn's result for a fresh child at its prompt: one
// info line for a parented child. Like the restart's line it goes past the
// notifier's dedup state, under its own identity in the inbox: the same line
// committed again, pending or consumed, is not written twice. A start that
// carries a kickoff writes nothing: that turn's end is what the parent waits
// for.
func (d *TransitionDaemon) emitFreshStartBoot(inst *Instance, event TransitionNotificationEvent, tok freshStartToken, selfConductor bool) TransitionNotificationEvent {
	markFreshStartBoot(inst.ID, tok, event.Timestamp)
	event.DeliveryResult = transitionDeliveryDropped
	if selfConductor || inst.ReportTargetID() == "" {
		return event
	}
	if tok.Kickoff {
		_ = BumpInboxStats(strings.TrimSpace(inst.ParentSessionID), func(s *InboxStats) { s.NoiseSuppressed++ })
		return event
	}
	event.Tier = TurnTierInfo
	event.Trigger = TurnTriggerSystem
	event.Text = "Started; at its prompt, no turn yet."
	event.LastOutputHash = "fresh-start:" + tok.At.UTC().Format(time.RFC3339Nano)
	return d.commitRestartRecord(inst, event)
}

// sweepFreshStartTokens spends tokens silently: on a turn, and past
// restartTokenOrphanAge, whether or not a profile still has the session.
func (d *TransitionDaemon) sweepFreshStartTokens(byID map[string]*Instance, now time.Time) {
	dir, err := runtimeDataPath(freshStartDir)
	if err != nil {
		return
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		tok, ok := readFreshStartToken(id)
		inst := byID[id]
		switch {
		case !ok:
			clearFreshStartToken(id) // unreadable: nothing to judge by
		case now.Sub(tok.At) > restartTokenOrphanAge, inst != nil && freshStartTurnSeen(inst, tok):
			spendFreshStartToken(id, tok)
		}
	}
}
