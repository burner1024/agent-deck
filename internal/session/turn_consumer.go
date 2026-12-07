package session

import (
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/tmux"
)

// Turn consumer: the reply record of a Claude child's turn comes from the
// turn's end, never from a status flip.
//
// A hooked child spools its turn edges (turn_spool.go): the prompt (with
// Claude's prompt_id), the Stop (its text), our own Stop block, StopFailure,
// SessionEnd and permission prompts. The consumer pairs them by prompt_id,
// reads the transcript forward once to see where each turn's records are,
// and records a turn when it ended:
//
//   - a Stop of the turn and the turn_duration Claude writes after its Stop
//     hooks ran and did not block it (a Stop another hook blocked has a
//     feedback record and no turn_duration: the turn goes on);
//   - our own Stop block: the turn ends for its senders with the blocked
//     Stop's text, and the continuation is an inbox turn for the parent;
//   - StopFailure (an API error), SessionEnd, or the end of the Claude
//     process that ran the turn;
//   - bounded fallbacks: a later prompt record, a turn_duration with no Stop
//     within turnStopWait, an API error record or a stop_reason end with no
//     growth for turnStopWait.
//
// A child with no spool entries (hooks off, or an old hook binary that never
// writes the turn spool) gets the same rules without the Stop: its turns
// open on prompt records and end on turn_duration or the fallbacks.
//
// The record enters emitTurn's tail (emitClassifiedTurn): tiering, the noise
// rule, the journal and the commit, under the turn's prompt key.

// Turn notes (TransitionNotificationEvent.Note).
const (
	TurnNoteAttention = "attention" // waiting on a permission prompt or a dialog
	TurnNoteError     = "error"     // the screen shows an error; the turn has not ended
	TurnNoteNoTurn    = "no_turn"   // a send that started no turn
	TurnNoteStopped   = "stopped"   // the session stopped with an owed answer
	TurnNoteFollowUp  = "follow_up" // follows an earlier reply of the same turn
)

const (
	// turnStopWait bounds every wait for an event that may never come: a
	// Stop after turn_duration, growth after an API error or a stop_reason
	// end on a build without turn_duration, a prompt record after a prompt.
	turnStopWait = 30 * time.Second
	// turnClosedKeep bounds the closed-turn memory that drops late Stops.
	turnClosedKeep = 64
	// turnReplyAttempts bounds the retries of a reply copy whose commit keeps
	// failing; past it the copy is dead-lettered.
	turnReplyAttempts = 5
	// turnPaneCheckEvery bounds how often the pane rule reads the pane's
	// process tree for one child.
	turnPaneCheckEvery = 10 * time.Second
	// turnErrorSamples is how many passes in a row must see the error status
	// before the error note goes out.
	turnErrorSamples = 2
)

// turnNow is the consumer's clock (a seam for tests).
var turnNow = time.Now

// errNoPane: the instance has no tmux session to read.
var errNoPane = errors.New("instance has no tmux session")

// turnPanePID returns the pane's root process (a seam for tests).
var turnPanePID = func(inst *Instance) (int, error) {
	ts := inst.GetTmuxSession()
	if ts == nil {
		return 0, errNoPane
	}
	return ts.PanePID()
}

// turnConsumerState is the per (profile, child) state, persisted after each
// pass that changed it.
type turnConsumerState struct {
	Transcript string `json:"transcript,omitempty"`
	Offset     int64  `json:"offset"`
	Seeded     bool   `json:"seeded,omitempty"`
	// Hooked is set once a spool entry was seen: the child's turns need a
	// prompt entry or a prompt record to open, and close on its Stop.
	Hooked bool `json:"hooked,omitempty"`
	// DurationSeen: this transcript writes turn_duration (rule (c) waits for
	// it instead of a stop_reason).
	DurationSeen bool `json:"duration_seen,omitempty"`
	// Cur is the turn the transcript is in as of Offset (records without a
	// promptId belong to it).
	Cur        string          `json:"cur,omitempty"`
	PendingCmd *turnRec        `json:"pending_cmd,omitempty"`
	Turns      []*consumerTurn `json:"turns,omitempty"`
	Closed     []closedTurn    `json:"closed,omitempty"`
	Owed       []owedSender    `json:"owed,omitempty"`
	Replies    []pendingReply  `json:"replies,omitempty"`
	Size       int64           `json:"size"`
	GrewAt     time.Time       `json:"grew_at"`
	ErrSamples int             `json:"err_samples,omitempty"`
	PaneAt     time.Time       `json:"pane_at"`
}

// consumerTurn is one open turn.
type consumerTurn struct {
	ID         string     `json:"id"`
	PromptID   string     `json:"prompt_id,omitempty"`
	SessionID  string     `json:"session_id,omitempty"`
	Transcript string     `json:"transcript,omitempty"`
	Proc       ClaudeProc `json:"proc"`
	// PanePID is the pane's root process when the turn was first checked:
	// another one later means the pane was respawned (a restart) and the
	// turn's process with it.
	PanePID   int       `json:"pane_pid,omitempty"`
	Hooked    bool      `json:"hooked,omitempty"`
	Prompt    string    `json:"prompt,omitempty"`
	Sender    string    `json:"sender,omitempty"`
	Senders   []string  `json:"senders,omitempty"`
	OpenedAt  time.Time `json:"opened_at"`
	SP        int64     `json:"sp"`
	Rec       bool      `json:"rec,omitempty"`
	RecUUID   string    `json:"rec_uuid,omitempty"`
	Trigger   string    `json:"trigger,omitempty"`
	TypedCmd  bool      `json:"typed_cmd,omitempty"`
	Feedback  int       `json:"feedback,omitempty"`
	FollowSeq int       `json:"follow_seq,omitempty"`
	// Continuation: our own Stop block ended this turn for its senders; what
	// runs on is an inbox turn for the parent.
	Continuation bool           `json:"continuation,omitempty"`
	LastUUID     string         `json:"last_uuid,omitempty"`
	LastText     string         `json:"last_text,omitempty"`
	LastStop     string         `json:"last_stop,omitempty"`
	TextPending  bool           `json:"text_pending,omitempty"`
	APIErr       string         `json:"api_err,omitempty"`
	EndMarker    bool           `json:"end_marker,omitempty"`
	EndAt        time.Time      `json:"end_at"`
	Stop         *turnStopState `json:"stop,omitempty"`
	Failure      string         `json:"failure,omitempty"`
	SessionEnd   bool           `json:"session_end,omitempty"`
	Superseded   bool           `json:"superseded,omitempty"`
	AttnText     string         `json:"attn_text,omitempty"`
	ErrNoted     bool           `json:"err_noted,omitempty"`
	NoTurnNoted  bool           `json:"no_turn_noted,omitempty"`
	// Closed: recorded (or dropped); kept until the follow-up window of a
	// continuation passes.
	Closed bool `json:"closed,omitempty"`
}

type turnStopState struct {
	Text    string    `json:"text,omitempty"`
	HasText bool      `json:"has_text,omitempty"`
	Active  bool      `json:"active,omitempty"`
	Blocked bool      `json:"blocked,omitempty"`
	At      time.Time `json:"at"`
	// N is the turn's continuation number when the Stop came: our own block
	// is recorded under it, before the feedback record counts the block.
	N int `json:"n"`
	// Size is the transcript size when the Stop hook ran (-1 unknown). The
	// Stop came after a feedback record that starts below it, so that record
	// does not reject it: entries are applied before the records they follow.
	Size int64 `json:"size"`
}

type closedTurn struct {
	ID string `json:"id"`
	// N is the continuation number the record was made at; a Stop of the
	// same turn after a later feedback record is a follow-up, one at N or
	// before is a late Stop and is dropped.
	N         int       `json:"n"`
	FollowSeq int       `json:"follow_seq,omitempty"`
	At        time.Time `json:"at"`
	Sender    string    `json:"sender,omitempty"`
}

type owedSender struct {
	From string    `json:"from"`
	At   time.Time `json:"at"`
}

type pendingReply struct {
	FailedReply
	Attempts int `json:"attempts"`
}

func turnConsumerStatePath(profile, childID string) string {
	return filepath.Join(runtimeDirOrTemp("turn-consumer"), sanitizeInboxName(profile), sanitizeInboxName(childID)+".json")
}

func loadTurnConsumerState(profile, childID string) *turnConsumerState {
	st := &turnConsumerState{}
	data, err := os.ReadFile(turnConsumerStatePath(profile, childID))
	if err == nil {
		if json.Unmarshal(data, st) != nil {
			commsLog.Warn("turn_consumer_state_unreadable", slog.String("child", childID))
			st = &turnConsumerState{}
		}
	}
	return st
}

func saveTurnConsumerState(profile, childID string, st *turnConsumerState) error {
	path := turnConsumerStatePath(profile, childID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return atomicWriteFile(path, data, 0o600)
}

// turnConsumerCandidate reports a child the consumer may own: a local
// Claude-compatible session.
func turnConsumerCandidate(inst *Instance) bool {
	return inst != nil && IsClaudeCompatible(inst.Tool) && !strings.EqualFold(strings.TrimSpace(inst.Tool), "pi")
}

// turnOwned reports whether the consumer, not the status paths, makes inst's
// reply records: a Claude child whose hooks have written the turn spool. A
// child that never did (hooks off, or a hook binary from before the turn
// spool) keeps the status paths.
func (d *TransitionDaemon) turnOwned(profile string, inst *Instance) bool {
	return turnConsumerCandidate(inst) && d.turnHooked[profile][inst.ID]
}

// consumeTurns runs the consumer for every child it owns in profile, and
// takes ownership of a child at its first turn spool entry. It runs before
// the status paths of the pass, so they already skip a child it took.
func (d *TransitionDaemon) consumeTurns(profile string, byID map[string]*Instance, statuses map[string]string) {
	if d.turnLocks == nil {
		d.turnLocks = map[string]*os.File{}
	}
	if d.turnLocks[profile] == nil {
		lock, err := lockTurnConsumer(profile)
		if err != nil {
			commsLog.Debug("turn_consumer_lock_busy", slog.String("profile", profile), slog.String("error", err.Error()))
			return
		}
		d.turnLocks[profile] = lock
	}
	if d.turnHooked == nil {
		d.turnHooked = map[string]map[string]bool{}
	}
	if d.turnHooked[profile] == nil {
		d.turnHooked[profile] = map[string]bool{}
	}
	hooked := d.turnHooked[profile]
	now := turnNow()
	if now.Sub(d.turnPrunedAt) > time.Hour {
		d.turnPrunedAt = now
		PruneTurnSpool(now)
	}
	notifyEnabled := GetNotificationsSettings().GetTransitionEventsEnabled()
	for id, inst := range byID {
		if !turnConsumerCandidate(inst) {
			continue
		}
		known, checked := hooked[id]
		if !checked {
			known = loadTurnConsumerState(profile, id).Hooked
			hooked[id] = known
		}
		if !known && !turnSpoolHasEntries(id) {
			continue
		}
		d.consumeChildTurns(profile, inst, byID, statuses[id], notifyEnabled && instanceAcceptsTransitionEvents(inst), now)
	}
	for id := range hooked {
		if byID[id] == nil {
			delete(hooked, id)
		}
	}
}

// childTurnPass is one pass over one child.
type childTurnPass struct {
	d       *TransitionDaemon
	profile string
	inst    *Instance
	byID    map[string]*Instance
	status  string
	emit    bool
	now     time.Time
	st      *turnConsumerState
	dirty   bool
	// pane is the pane's own Claude PIDs (nil until read; ok false when
	// unreadable).
	pane     map[int]bool
	paneRead bool
	paneOK   bool
	// panePIDVal is the pane's root process (panePIDRead once read).
	panePIDRead bool
	panePIDVal  int
	panePIDErr  error
	// deferred holds Stops of a turn already recorded: whether one is a
	// follow-up (a feedback record reopened the turn) or a late Stop is only
	// known after the transcript read.
	deferred []TurnSpoolEntry
}

func (d *TransitionDaemon) consumeChildTurns(profile string, inst *Instance, byID map[string]*Instance, status string, emit bool, now time.Time) {
	if d.turnHooked == nil {
		d.turnHooked = map[string]map[string]bool{}
	}
	if d.turnHooked[profile] == nil {
		d.turnHooked[profile] = map[string]bool{}
	}
	p := &childTurnPass{d: d, profile: profile, inst: inst, byID: byID, status: normalizeStatusString(status), emit: emit, now: now,
		st: loadTurnConsumerState(profile, inst.ID)}
	defer func() { d.turnHooked[profile][inst.ID] = p.st.Hooked }()
	entries := ReadTurnSpool(inst.ID)
	for _, e := range entries {
		p.applyEntry(e)
	}
	p.readTranscript()
	for _, e := range p.deferred {
		if t := p.turnForEntry(e); t != nil {
			p.applyEntry(e)
		} else {
			commsLog.Debug("turn_stop_late", slog.String("child", inst.ID), slog.String("prompt", e.PromptID))
		}
	}
	p.deferred = nil
	p.evaluate()
	p.retryReplies()
	if p.dirty || len(entries) > 0 {
		if err := saveTurnConsumerState(profile, inst.ID, p.st); err != nil {
			// Keep the entries: the next pass applies them again (each is
			// idempotent by prompt id and the closed list).
			commsLog.Warn("turn_consumer_state_write_failed", slog.String("child", inst.ID), slog.String("error", err.Error()))
			return
		}
	}
	for _, e := range entries {
		RemoveTurnSpoolEntry(e)
	}
}

// --- spool entries ---

func (p *childTurnPass) turn(id string) *consumerTurn {
	for _, t := range p.st.Turns {
		if t.ID == id {
			return t
		}
	}
	return nil
}

func (p *childTurnPass) closed(id string) *closedTurn {
	for i := range p.st.Closed {
		if p.st.Closed[i].ID == id {
			return &p.st.Closed[i]
		}
	}
	return nil
}

// counts decides whether an entry comes from the pane's own Claude: a
// usable PID must be the pane's Claude while it lives (a nested `claude -p`
// or a Claude in another pane that inherited the instance id is not); an
// entry whose PID is gone or cannot be checked is taken on its session.
func (p *childTurnPass) counts(e TurnSpoolEntry) bool {
	if e.V < TurnSpoolVersion || e.Proc.Nested {
		return false
	}
	if e.Proc.Usable() {
		if e.Proc.Liveness() != claudeProcAlive {
			return true
		}
		own, ok := p.paneClaude(e.Proc.ConfigDir)
		return !ok || own[e.Proc.PID]
	}
	sid := strings.TrimSpace(p.inst.ClaudeSessionID)
	return sid == "" || e.SessionID == "" || e.SessionID == sid || p.turnOfSession(e.SessionID)
}

func (p *childTurnPass) turnOfSession(sessionID string) bool {
	for _, t := range p.st.Turns {
		if t.SessionID == sessionID {
			return true
		}
	}
	return false
}

// panePID is the pane's root process, read once per pass.
func (p *childTurnPass) panePID() (int, error) {
	if !p.panePIDRead {
		p.panePIDRead = true
		p.panePIDVal, p.panePIDErr = turnPanePID(p.inst)
	}
	return p.panePIDVal, p.panePIDErr
}

func (p *childTurnPass) paneClaude(configDir string) (map[int]bool, bool) {
	if p.paneRead {
		return p.pane, p.paneOK
	}
	p.paneRead = true
	pid, err := p.panePID()
	if err != nil {
		if errors.Is(err, tmux.ErrPaneTargetGone) {
			p.pane, p.paneOK = map[int]bool{}, true
		}
		return p.pane, p.paneOK
	}
	if configDir == "" {
		configDir = GetClaudeConfigDirForInstance(p.inst)
	}
	p.pane, p.paneOK = paneClaudeProcs(pid, configDir)
	return p.pane, p.paneOK
}

func (p *childTurnPass) applyEntry(e TurnSpoolEntry) {
	if !p.counts(e) {
		commsLog.Info("turn_spool_entry_foreign", slog.String("child", p.inst.ID), slog.String("kind", e.Kind),
			slog.Int("pid", e.Proc.PID), slog.String("session", e.SessionID))
		return
	}
	p.dirty = true
	p.st.Hooked = true
	at := time.UnixMilli(e.TSignal)
	switch e.Kind {
	case TurnKindPrompt:
		p.openFromEntry(e, at)
	case TurnKindStop:
		t := p.turnForEntry(e)
		switch {
		case t != nil:
		case e.PromptID != "" && p.closed(e.PromptID) != nil:
			p.deferred = append(p.deferred, e)
			return
		case e.PromptID != "":
			// A Stop whose prompt entry this consumer never saw (the hook
			// binary was upgraded mid-turn): the turn is the prompt id's,
			// its record is found by promptId.
			t = p.newTurn(e.PromptID, e, at, true)
		default:
			commsLog.Debug("turn_stop_unpaired", slog.String("child", p.inst.ID), slog.String("session", e.SessionID))
			return
		}
		t.Stop = &turnStopState{Text: e.Text, HasText: e.HasText, Active: e.StopHookActive, At: at, N: t.Feedback, Size: e.Size}
	case TurnKindStopBlocked:
		if t := p.turnForEntry(e); t != nil && t.Stop != nil {
			t.Stop.Blocked = true
		}
	case TurnKindStopFailure:
		if t := p.turnForEntry(e); t != nil {
			t.Failure = strings.TrimSpace(e.Text)
			if t.Failure == "" {
				t.Failure = "API error"
			}
		}
	case TurnKindSessionEnd:
		matched := false
		for _, t := range p.st.Turns {
			if !t.Closed && sameTurnSession(t, e) {
				t.SessionEnd, matched = true, true
			}
		}
		if !matched {
			// The turn may be one only the transcript shows (opened by a
			// prompt no hook spooled): pair it after the transcript read.
			p.deferred = append(p.deferred, e)
		}
	case TurnKindAttention:
		if t := p.turnForEntry(e); t != nil {
			p.attentionNote(t, e)
		}
	}
}

// sameTurnSession reports whether entry e may belong to turn t by session: a
// turn opened from the transcript alone has no session id of its own.
func sameTurnSession(t *consumerTurn, e TurnSpoolEntry) bool {
	return e.SessionID == "" || t.SessionID == "" || t.SessionID == e.SessionID
}

// turnForEntry finds the open turn an entry belongs to: by prompt id, else
// the newest open turn of its session.
func (p *childTurnPass) turnForEntry(e TurnSpoolEntry) *consumerTurn {
	if e.PromptID != "" {
		if t := p.turn(e.PromptID); t != nil && !t.Closed {
			return t
		}
		return nil
	}
	for i := len(p.st.Turns) - 1; i >= 0; i-- {
		t := p.st.Turns[i]
		if !t.Closed && sameTurnSession(t, e) {
			return t
		}
	}
	return nil
}

func (p *childTurnPass) openFromEntry(e TurnSpoolEntry, at time.Time) {
	id := e.PromptID
	if id == "" {
		id = "e:" + e.ID()
	}
	if p.closed(id) != nil {
		return
	}
	if t := p.turn(id); t != nil {
		// The transcript showed the prompt record first (same pass): the
		// entry adds what only the hook knows.
		if !t.Hooked {
			t.Hooked, t.SessionID, t.Proc, t.SP, t.Transcript = true, e.SessionID, e.Proc, e.Size, e.Transcript
			if s := strings.TrimSpace(e.Sender); s != "" {
				t.Sender = s
			}
		}
		return
	}
	// /clear or /resume in the same process: a prompt of another session
	// from the same Claude closes that process's older session's turn.
	for _, t := range p.st.Turns {
		if !t.Closed && t.SessionID != "" && e.SessionID != "" && t.SessionID != e.SessionID &&
			t.Proc.PID != 0 && t.Proc.PID == e.Proc.PID {
			t.Superseded = true
		}
	}
	p.newTurn(id, e, at, true)
}

func (p *childTurnPass) newTurn(id string, e TurnSpoolEntry, at time.Time, hooked bool) *consumerTurn {
	t := &consumerTurn{ID: id, PromptID: e.PromptID, SessionID: e.SessionID, Proc: e.Proc, Hooked: hooked,
		Prompt: e.Prompt, Sender: strings.TrimSpace(e.Sender), OpenedAt: at, SP: e.Size, Transcript: e.Transcript}
	if t.Sender == "" && e.Prompt != "" {
		t.Sender = PromptSender(e.Prompt)
	}
	if e.Prompt != "" {
		t.Trigger, _ = commsPromptTrigger(e.Prompt)
	}
	p.st.Turns = append(p.st.Turns, t)
	return t
}

// --- transcript ---

// transcriptPath is the transcript the newest hooked turn named (the hook
// knows it at once after /clear or /resume), else the instance's.
func (p *childTurnPass) transcriptPath() string {
	for i := len(p.st.Turns) - 1; i >= 0; i-- {
		if t := p.st.Turns[i]; t.Hooked && t.Transcript != "" {
			return t.Transcript
		}
	}
	return p.inst.GetJSONLPath()
}

func (p *childTurnPass) readTranscript() {
	path := p.transcriptPath()
	if path == "" {
		return
	}
	if p.st.Transcript != path {
		if p.st.Transcript != "" {
			// The child moved to another conversation (/clear, /resume, a
			// restart into a new session): finish the old file first.
			p.readFrom(p.st.Transcript)
		}
		p.st.Transcript, p.st.Offset, p.st.Seeded, p.st.Cur, p.st.PendingCmd = path, 0, false, "", nil
		p.st.DurationSeen = false
		p.dirty = true
	}
	if !p.st.Seeded {
		p.seed(path)
	}
	p.readFrom(path)
}

// seed is the first sight of a transcript: start at its last prompt record.
// A turn that already ended there (a turn_duration, or a stop_reason end on
// its last assistant record) is closed and records nothing, unless a spool
// entry opened it; any other is adopted as open.
func (p *childTurnPass) seed(path string) {
	p.st.Seeded = true
	p.dirty = true
	info, err := os.Stat(path)
	if err != nil {
		p.st.Seeded = false
		return
	}
	const window = 2 << 20
	from := int64(0)
	if info.Size() > window {
		from = info.Size() - window
	}
	recs, _, err := readTurnRecordsFrom(path, from)
	if err != nil {
		p.st.Seeded = false
		return
	}
	last := -1
	for i, r := range recs {
		if r.promptCandidate() && !r.isCommand() {
			last = i
		}
	}
	if last < 0 {
		p.st.Offset = info.Size()
		return
	}
	prompt := recs[last]
	id := prompt.PromptID
	if id == "" {
		id = "r:" + prompt.UUID
	}
	if p.turn(id) != nil || (prompt.PromptID == "" && p.matchPromptEntry(prompt) != "") {
		p.st.Offset = prompt.Off // a spooled turn: read its records
		return
	}
	ended := false
	for _, r := range recs[last+1:] {
		if r.isTurnDuration() {
			ended = true
			p.st.DurationSeen = true
		}
		if r.Type == "assistant" && !r.Sidechain && r.Text != "" && turnEnded(r.StopReason) {
			ended = true
		}
	}
	if ended {
		p.rememberClosed(closedTurn{ID: id, At: p.now})
		p.st.Offset = info.Size()
		return
	}
	p.st.Offset = prompt.Off
}

// readTurnRecordsFrom reads from an offset that may fall inside a line: the
// partial first line is dropped.
func readTurnRecordsFrom(path string, from int64) ([]turnRec, int64, error) {
	if from == 0 {
		return readTurnRecords(path, 0)
	}
	f, err := os.Open(path) // #nosec G304 -- see readTurnRecords
	if err != nil {
		return nil, from, err
	}
	buf := make([]byte, 64<<10)
	n, _ := f.ReadAt(buf, from)
	_ = f.Close()
	for i := 0; i < n; i++ {
		if buf[i] == '\n' {
			return readTurnRecords(path, from+int64(i)+1)
		}
	}
	return nil, from, nil
}

func (p *childTurnPass) readFrom(path string) {
	recs, next, err := readTurnRecords(path, p.st.Offset)
	if errors.Is(err, errTurnTranscriptShrank) {
		commsLog.Warn("turn_transcript_shrank", slog.String("child", p.inst.ID), slog.String("path", path))
		p.st.Offset, p.st.Seeded = 0, false
		p.dirty = true
		return
	}
	if err != nil {
		return
	}
	if next != p.st.Offset {
		p.st.Offset = next
		p.st.Size, p.st.GrewAt = next, p.now
		p.dirty = true
	}
	for _, r := range recs {
		p.applyRecord(r)
	}
}

func (p *childTurnPass) cur() *consumerTurn {
	if p.st.Cur == "" {
		return nil
	}
	if t := p.turn(p.st.Cur); t != nil {
		return t
	}
	return nil
}

func (p *childTurnPass) applyRecord(r turnRec) {
	if r.Sidechain {
		return
	}
	if pc := p.st.PendingCmd; pc != nil && !(r.Type == "user" && r.Meta) {
		// A <command-name> record starts a turn only when the model answers it.
		p.st.PendingCmd = nil
		if r.Type == "assistant" {
			p.openFromRecord(*pc)
		}
	}
	switch r.Type {
	case "user":
		if r.isFeedback() {
			if t := p.turnByRecord(r); t != nil {
				p.feedback(t, r.Off)
			} else if c := p.closed(r.PromptID); c != nil && r.PromptID != "" {
				p.reopenFollowUp(*c)
			}
			return
		}
		if r.promptCandidate() {
			if r.isCommand() && r.PromptID == "" {
				rc := r
				p.st.PendingCmd = &rc
				return
			}
			p.openFromRecord(r)
			return
		}
		if t := p.cur(); t != nil && r.ToolResult {
			t.APIErr = ""
			t.TextPending = true
		}
	case "assistant":
		t := p.cur()
		if t == nil {
			return
		}
		if r.APIError {
			t.APIErr = r.apiErrorText()
			return
		}
		t.APIErr = ""
		if r.Text != "" {
			t.LastUUID, t.LastText, t.LastStop = r.UUID, r.Text, r.StopReason
			t.TextPending = r.ToolUse
		} else if r.ToolUse {
			t.TextPending = true
		}
	case "system":
		if r.isTurnDuration() {
			p.st.DurationSeen = true
			if t := p.cur(); t != nil && !t.EndMarker {
				t.EndMarker, t.EndAt = true, p.now
			}
		}
	case "attachment":
		if r.QueuedPrompt != "" {
			if t := p.cur(); t != nil {
				if from := PromptSender(r.QueuedPrompt); from != "" {
					t.Senders = appendUnique(t.Senders, from)
				}
			}
		}
	}
}

// turnByRecord finds the turn a record with a promptId belongs to (open or
// closed), else the transcript's current turn.
func (p *childTurnPass) turnByRecord(r turnRec) *consumerTurn {
	if r.PromptID != "" {
		return p.turn(r.PromptID)
	}
	return p.cur()
}

// feedback is a Stop hook block in the transcript: the turn goes on. Its
// pending Stop was not the end, unless it was our own block (already
// recorded for the senders). A turn recorded by a fallback that goes on now
// gets a follow-up record when it ends again.
func (p *childTurnPass) feedback(t *consumerTurn, off int64) {
	t.Feedback++
	t.EndMarker = false
	switch {
	case t.Stop == nil || t.Stop.Blocked:
	case t.Stop.Size > off:
		t.Stop.N = t.Feedback // the continuation's own Stop, spooled before this record was read
	default:
		t.Stop = nil // a rejected Stop's text is never the reply
	}
	p.st.Cur = t.ID
}

// reopenFollowUp reopens a recorded turn that a Stop hook block sent on:
// its next end is a follow-up record under the turn's one follow-up key.
func (p *childTurnPass) reopenFollowUp(c closedTurn) {
	t := &consumerTurn{ID: c.ID, PromptID: c.ID, Hooked: true, Rec: true, Sender: c.Sender,
		Feedback: c.N + 1, FollowSeq: c.FollowSeq + 1, OpenedAt: p.now, Trigger: TurnTriggerInbox}
	p.st.Turns = append(p.st.Turns, t)
	p.st.Closed = removeClosed(p.st.Closed, c.ID)
	p.st.Cur = c.ID
}

func removeClosed(list []closedTurn, id string) []closedTurn {
	out := list[:0]
	for _, c := range list {
		if c.ID != id {
			out = append(out, c)
		}
	}
	return out
}

func (p *childTurnPass) openFromRecord(r turnRec) {
	id := r.PromptID
	if id == "" {
		id = p.matchPromptEntry(r)
	}
	if id == "" {
		id = "r:" + r.UUID
	}
	if c := p.closed(id); c != nil {
		p.st.Cur = ""
		return
	}
	t := p.turn(id)
	if t == nil {
		t = p.newTurn(id, TurnSpoolEntry{PromptID: r.PromptID, Prompt: r.Text}, p.now, false)
	}
	t.Rec, t.RecUUID = true, r.UUID
	trig, from := classifyTrigger(transcriptTurnRecord{IsMeta: r.Meta, TurnOrigin: r.TurnOrigin, Origin: struct {
		Kind string `json:"kind"`
	}{Kind: r.OriginKind}, Message: struct {
		Content json.RawMessage `json:"content"`
	}{Content: mustJSONString(r.Text)}})
	t.Trigger = trig
	if t.Sender == "" {
		t.Sender = from
	}
	t.TypedCmd = r.isCommand()
	// Rule (b): a later prompt record ends every older open turn.
	for _, o := range p.st.Turns {
		if o != t && !o.Closed && o.Rec {
			o.Superseded = true
		}
	}
	p.st.Cur = id
}

// matchPromptEntry pairs a prompt record without a promptId (an older
// Claude) with the oldest open hooked turn still waiting for its record whose
// prompt text it carries.
func (p *childTurnPass) matchPromptEntry(r turnRec) string {
	want := normalizeTurnPrompt(r.Text)
	for _, t := range p.st.Turns {
		if t.Closed || t.Rec || t.PromptID != "" || !t.Hooked {
			continue
		}
		if promptMatches(t.Prompt, want) || strings.HasPrefix(want, normalizeTurnPrompt(t.Prompt)) {
			return t.ID
		}
	}
	return ""
}

func mustJSONString(s string) json.RawMessage {
	b, _ := json.Marshal(s)
	return b
}

func appendUnique(list []string, v string) []string {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}

// --- ends ---

// endVerdict is why a turn ends now ("" when it does not).
type endVerdict struct {
	why  string // stop | blocked | failure | session_end | process | next_prompt | duration | api_error | stop_reason
	text string
	uuid string
	err  bool
}

func (p *childTurnPass) evaluate() {
	if p.status == string(StatusError) {
		p.st.ErrSamples++
	} else {
		p.st.ErrSamples = 0
	}
	growthQuiet := p.now.Sub(p.st.GrewAt) >= turnStopWait
	var keep []*consumerTurn
	for _, t := range p.st.Turns {
		if t.Closed {
			continue
		}
		v := p.verdict(t, growthQuiet)
		switch {
		case v.why == "":
			p.openTurnNotes(t, growthQuiet)
			keep = append(keep, t)
			continue
		case v.why == "no_turn":
			p.noTurnNote(t)
			p.rememberClosed(closedTurn{ID: t.ID, N: t.Feedback, At: p.now})
			continue
		}
		if !p.record(t, v) {
			keep = append(keep, t) // a transient commit failure: next pass
			continue
		}
		if v.why == "blocked" {
			// The continuation is an inbox turn for the parent only.
			t.Continuation, t.Stop, t.EndMarker = true, nil, false
			t.Sender, t.Senders, t.Trigger = "", nil, TurnTriggerInbox
			t.LastUUID, t.LastText, t.TextPending = "", "", false
			keep = append(keep, t)
			continue
		}
		p.rememberClosed(closedTurn{ID: t.ID, N: t.Feedback, FollowSeq: t.FollowSeq, At: p.now, Sender: t.Sender})
	}
	p.st.Turns = keep
	p.dirty = true
	p.expireOwed()
}

func (p *childTurnPass) verdict(t *consumerTurn, growthQuiet bool) endVerdict {
	text := t.LastText
	uuid := ""
	if t.EndMarker && !t.TextPending {
		uuid = t.LastUUID
	}
	switch {
	case t.Failure != "":
		return endVerdict{why: "failure", text: "ended with API error: " + t.Failure, err: true}
	case t.Stop != nil && t.Stop.Blocked:
		return endVerdict{why: "blocked", text: stopText(t), uuid: ""}
	case t.Stop != nil && t.EndMarker:
		return endVerdict{why: "stop", text: stopText(t), uuid: uuid}
	case t.SessionEnd:
		return endVerdict{why: "session_end", text: lastTextNote("the session stopped mid-turn", text)}
	case t.Superseded:
		if t.Stop != nil {
			return endVerdict{why: "next_prompt", text: stopText(t)}
		}
		return endVerdict{why: "next_prompt", text: lastTextNote("the turn ended without a Stop", text)}
	}
	if p.processGone(t) {
		if t.Stop != nil {
			return endVerdict{why: "process", text: stopText(t)}
		}
		return endVerdict{why: "process", text: lastTextNote("the Claude process ended mid-turn", text)}
	}
	waited := func(since time.Time) bool { return !since.IsZero() && p.now.Sub(since) >= turnStopWait }
	switch {
	case t.EndMarker && (!t.Hooked || waited(t.EndAt)):
		// Rule (c): the turn ended in the transcript and no Stop came (or
		// none is expected: no hooks).
		return endVerdict{why: "duration", text: text, uuid: uuid}
	case t.APIErr != "" && t.Stop == nil && growthQuiet && waited(t.OpenedAt):
		return endVerdict{why: "api_error", text: "ended with API error " + t.APIErr, err: true}
	case !p.st.DurationSeen && t.Rec && turnEnded(t.LastStop) && !t.TextPending && growthQuiet &&
		(t.Stop == nil || waited(t.Stop.At)):
		// A build without turn_duration: the stop_reason end, quiet for the bound.
		if t.Stop != nil {
			return endVerdict{why: "stop_reason", text: stopText(t), uuid: t.LastUUID}
		}
		return endVerdict{why: "stop_reason", text: text, uuid: t.LastUUID}
	case t.Hooked && !t.Rec && t.Stop == nil && growthQuiet && waited(t.OpenedAt):
		// A prompt entry with no prompt record: someone's UserPromptSubmit
		// hook blocked it, or the input never became a turn.
		return endVerdict{why: "no_turn"}
	}
	return endVerdict{}
}

func stopText(t *consumerTurn) string {
	if t.Stop != nil && t.Stop.HasText {
		return strings.TrimSpace(t.Stop.Text)
	}
	return t.LastText
}

func lastTextNote(what, text string) string {
	if strings.TrimSpace(text) == "" {
		return what + "; it wrote no text"
	}
	return what + "; this is its last text:\n" + text
}

// processGone applies rule (a): the turn's Claude process is gone (a usable
// PID), the pane is gone or was respawned, or no Claude process is left in
// the pane's process tree. The last needs a Claude that records its PID (the
// hook found its record): without one the tree cannot tell a live Claude.
func (p *childTurnPass) processGone(t *consumerTurn) bool {
	if t.Proc.Usable() {
		return t.Proc.Liveness() == claudeProcGone
	}
	if p.now.Sub(p.st.PaneAt) < turnPaneCheckEvery {
		return false
	}
	p.st.PaneAt = p.now
	root, err := p.panePID()
	switch {
	case errors.Is(err, tmux.ErrPaneTargetGone):
		return true
	case err != nil:
		return false
	case t.PanePID == 0:
		t.PanePID = root
	case t.PanePID != root:
		return true
	}
	if t.Proc.PID == 0 {
		return false
	}
	own, ok := p.paneClaude(t.Proc.ConfigDir)
	return ok && len(own) == 0
}

func (p *childTurnPass) rememberClosed(c closedTurn) {
	if prev := p.closed(c.ID); prev != nil {
		*prev = c
		return
	}
	p.st.Closed = append(p.st.Closed, c)
	if len(p.st.Closed) > turnClosedKeep {
		p.st.Closed = p.st.Closed[len(p.st.Closed)-turnClosedKeep:]
	}
}

// --- records ---

// promptKey is the record identity: the prompt and its continuation number
// (the Stop's, when a Stop ends the turn: our own block is recorded before
// its feedback record is counted).
func (t *consumerTurn) promptKey() string {
	n := t.Feedback
	if t.Stop != nil {
		n = t.Stop.N
	}
	return t.ID + "#" + strconv.Itoa(n)
}

// record commits a turn's end. false: a transient failure, retry next pass.
func (p *childTurnPass) record(t *consumerTurn, v endVerdict) bool {
	if !p.emit {
		return true
	}
	senders := []string{}
	if t.Sender != "" {
		senders = append(senders, t.Sender)
	}
	for _, s := range t.Senders {
		senders = appendUnique(senders, s)
	}
	to := p.status
	if to == "" || to == string(StatusRunning) || to == string(StatusStarting) {
		to = string(StatusWaiting)
	}
	if v.err {
		to = string(StatusError)
	}
	// Owed senders (#2473): a turn that answers someone and ends with
	// background work in flight is not their answer yet; the turn that ends
	// with none pays every owed sender. No record while work holds the turn.
	normalEnd := v.why == "stop" || v.why == "duration" || v.why == "stop_reason" || v.why == "next_prompt"
	if normalEnd && len(senders) > 0 && p.workInFlight() {
		for _, s := range senders {
			p.owe(s)
		}
		return true
	}
	if normalEnd && len(p.st.Owed) > 0 && !p.workInFlight() {
		for _, o := range p.st.Owed {
			senders = appendUnique(senders, o.From)
		}
		p.st.Owed = nil
	}
	if (v.why == "process" || v.why == "session_end") && len(p.st.Owed) > 0 {
		p.stoppedNote()
	}
	facts := TurnFacts{
		UUID:      v.uuid,
		Trigger:   t.Trigger,
		Text:      strings.TrimSpace(v.text),
		PromptKey: t.promptKey(),
	}
	if facts.Trigger == "" {
		facts.Trigger = TurnTriggerUnknown
	}
	if t.Continuation {
		facts.Trigger = TurnTriggerInbox
	}
	if len(senders) > 0 {
		facts.FromID, facts.ExtraFrom = senders[0], senders[1:]
	}
	if t.FollowSeq > 0 {
		facts.PromptKey = t.ID + "#f" + strconv.Itoa(t.FollowSeq)
		facts.Note = TurnNoteFollowUp
		facts.Text = "follows an earlier reply of this turn:\n" + facts.Text
	}
	facts.TextHash = turnTextHash(facts.Text)
	facts.Question = textAsksParent(facts.Text)
	facts.Done, facts.HasDone = ScanDoneSentinel(facts.Text)
	if !ResolveInboxConfigForInstance(parentInstanceFor(p.inst, p.byID)).GetQuestionWakes() {
		facts.Question = false
	}
	event := TransitionNotificationEvent{
		ChildSessionID: p.inst.ID, ChildTitle: p.inst.Title, Profile: p.profile,
		FromStatus: string(StatusRunning), ToStatus: to, Timestamp: p.now,
		Substate: string(turnCachedSubstate(p.inst)), ExitCode: p.inst.ExitCode(),
	}
	result, ok := p.d.emitClassifiedTurn(p.profile, p.inst, p.byID, event, facts, false, string(StatusRunning), to)
	if !ok {
		return false
	}
	for _, f := range p.d.notifier.takeReplyFailures(p.inst.ID) {
		p.st.Replies = append(p.st.Replies, pendingReply{FailedReply: f, Attempts: 1})
	}
	commsLog.Info("turn_recorded", slog.String("child", p.inst.ID), slog.String("key", facts.PromptKey),
		slog.String("why", v.why), slog.String("delivery", result.DeliveryResult))
	return true
}

// workInFlight is main's background-work judge (#2473): the transcript scan
// merged with the pane, background shells and Monitors included.
func (p *childTurnPass) workInFlight() bool {
	sc, ok := transcriptBackgroundScanFor(p.inst)
	pane := tmux.BackgroundWork{}
	if ts := p.inst.GetTmuxSession(); ts != nil {
		pane = ts.CachedBackgroundWork()
	}
	p.inst.mu.RLock()
	seen := p.inst.bgWorkPaneSeenAt
	p.inst.mu.RUnlock()
	work, _ := mergeBackgroundWork(pane, sc, ok, seen, p.now)
	return work.InFlight()
}

func (p *childTurnPass) owe(from string) {
	for _, o := range p.st.Owed {
		if o.From == from {
			return
		}
	}
	p.st.Owed = append(p.st.Owed, owedSender{From: from, At: p.now})
}

func (p *childTurnPass) expireOwed() {
	var keep []owedSender
	for _, o := range p.st.Owed {
		if p.now.Sub(o.At) <= heldSendMaxAge {
			keep = append(keep, o)
		}
	}
	p.st.Owed = keep
}

// retryReplies retries reply copies whose commit failed, a bounded number
// of times; then the copy is dead-lettered like an unresolvable record.
func (p *childTurnPass) retryReplies() {
	if len(p.st.Replies) == 0 {
		return
	}
	var keep []pendingReply
	for _, r := range p.st.Replies {
		sender := p.byID[r.SenderID]
		if sender == nil {
			continue
		}
		if err := p.d.notifier.commitReplyToSender(sender, r.Event); err == nil {
			continue
		}
		r.Attempts++
		if r.Attempts >= turnReplyAttempts {
			ev := r.Event
			ev.TargetSessionID = r.SenderID
			ev.DeadLetterReason = "reply_commit_failed"
			ev.Attempts = r.Attempts
			if _, err := writeDeadLetter(ev); err != nil {
				commsLog.Warn("turn_reply_dead_letter_failed", slog.String("child", p.inst.ID), slog.String("error", err.Error()))
			}
			commsLog.Warn("turn_reply_dead_lettered", slog.String("child", p.inst.ID), slog.String("sender", r.SenderID))
			continue
		}
		keep = append(keep, r)
	}
	p.st.Replies = keep
	p.dirty = true
}

// --- notes ---

// note commits a note about turn t (not its reply) to the parent and to the
// turn's senders, at info tier, under one key per turn and kind so a newer
// note replaces a pending one.
func (p *childTurnPass) note(t *consumerTurn, kind, text string, senders []string) {
	if !p.emit {
		return
	}
	key := kind
	if t != nil {
		key = t.ID + "#" + kind
	}
	ev := TransitionNotificationEvent{
		ChildSessionID: p.inst.ID, ChildTitle: p.inst.Title, Profile: p.profile,
		FromStatus: string(StatusRunning), ToStatus: string(StatusWaiting), Timestamp: p.now,
		Tier: TurnTierInfo, Trigger: TurnTriggerSystem, Text: text, TextHash: turnTextHash(text),
		PromptKey: key, Note: kind, LastOutputHash: PromptKeySignal(key),
	}
	if kind == TurnNoteError {
		ev.Tier, ev.ToStatus = TurnTierUrgent, string(StatusError)
	}
	if len(senders) > 0 {
		ev.FromID, ev.ExtraFrom = senders[0], senders[1:]
	}
	ev.TurnFingerprint = TurnFingerprint(ev)
	if committed, transient, reason := p.d.notifier.commitEventToInbox(ev); !committed {
		commsLog.Info("turn_note_not_committed", slog.String("child", p.inst.ID), slog.String("note", kind),
			slog.Bool("transient", transient), slog.String("reason", reason))
	}
	for _, f := range p.d.notifier.takeReplyFailures(p.inst.ID) {
		p.st.Replies = append(p.st.Replies, pendingReply{FailedReply: f, Attempts: 1})
	}
}

func (t *consumerTurn) senders() []string {
	out := []string{}
	if t.Sender != "" {
		out = append(out, t.Sender)
	}
	for _, s := range t.Senders {
		out = appendUnique(out, s)
	}
	return out
}

func (p *childTurnPass) attentionNote(t *consumerTurn, e TurnSpoolEntry) {
	text := "waiting on a permission prompt"
	if e.ToolName != "" {
		text += ": " + e.ToolName
		if e.ToolInput != "" {
			text += " " + e.ToolInput
		}
	}
	if t.AttnText == text {
		return
	}
	t.AttnText = text
	p.note(t, TurnNoteAttention, text, t.senders())
}

// openTurnNotes sends the error note of an open turn: urgent, once per turn,
// after turnErrorSamples passes in a row saw the error status.
func (p *childTurnPass) openTurnNotes(t *consumerTurn, _ bool) {
	if !t.ErrNoted && p.st.ErrSamples >= turnErrorSamples {
		t.ErrNoted = true
		p.note(t, TurnNoteError, "error on screen; the turn has not ended", t.senders())
	}
}

func (p *childTurnPass) noTurnNote(t *consumerTurn) {
	if t.NoTurnNoted || t.Sender == "" {
		return
	}
	t.NoTurnNoted = true
	p.note(t, TurnNoteNoTurn, "your message did not start a turn", []string{t.Sender})
}

func (p *childTurnPass) stoppedNote() {
	var senders []string
	for _, o := range p.st.Owed {
		senders = append(senders, o.From)
	}
	p.st.Owed = nil
	p.note(nil, TurnNoteStopped, "the session stopped before its background work reported back", senders)
}

// consumerHasOpenTurn reports whether the consumer holds an open turn for
// the child (idle exit waits for rule (a) then).
func consumerHasOpenTurn(profile, childID string) bool {
	st := loadTurnConsumerState(profile, childID)
	for _, t := range st.Turns {
		if !t.Closed {
			return true
		}
	}
	return false
}
