package session

import (
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/comms"
)

// Turn spool: the Claude hook handler's record of a hooked child's turn edges,
// read by the notify daemon's turn consumer (turn_consumer.go), which is its
// only reader and its only deleter. It is separate from the comms spool on
// purpose: that one feeds the ledger, is written only while the ledger is on,
// and keeps its own deletion rules; a turn edge must reach the reply record
// whatever the ledger switch says.
//
// Layout: <data>/runtime/turn-spool/<instance>/<ulid>.json, one small JSON
// file per edge (tmp + fsync + rename), the name ordering entries by signal
// time and the write time ordering two within one millisecond.

// TurnSpoolVersion is written on every entry. An entry without it came from a
// producer that predates the turn spool and is never trusted for order.
const TurnSpoolVersion = 1

// Turn spool kinds.
const (
	// TurnKindPrompt is a UserPromptSubmit: a turn opens.
	TurnKindPrompt = "prompt"
	// TurnKindStop is a Stop, written before the hook decides to block it.
	TurnKindStop = "stop"
	// TurnKindStopBlocked follows a TurnKindStop when this hook handler itself
	// blocked that Stop (its inbox drain): the turn ends for its senders and
	// the continuation is an inbox turn for the parent.
	TurnKindStopBlocked = "stop_blocked"
	// TurnKindStopFailure is a StopFailure: the turn ended on an API error
	// (Claude Code fires no Stop then; probe P3).
	TurnKindStopFailure = "stop_failure"
	// TurnKindSessionEnd is a SessionEnd: an open turn of its session closes.
	TurnKindSessionEnd = "session_end"
	// TurnKindAttention is a permission prompt or a dialog waiting on a person.
	TurnKindAttention = "attention"
)

const (
	turnSpoolTextBytes   = 16 << 10
	turnSpoolPromptBytes = 4 << 10
	turnSpoolToolBytes   = 512
	turnSpoolIDBytes     = 256
	turnSpoolPathBytes   = 4096
	turnSpoolMaxBytes    = 64 << 10
	// turnSpoolMaxFiles is the hard cap per instance. Attention entries make
	// room first; past that a new entry is refused and logged.
	turnSpoolMaxFiles = 1024
	// turnSpoolTTL equals the consumed-turn TTL: an entry older than the
	// ledger that would recognise its record again is dropped unread.
	turnSpoolTTL = consumedTurnsTTL
)

// TurnSpoolEntry is one spooled turn edge.
type TurnSpoolEntry struct {
	V         int    `json:"v"`
	Kind      string `json:"kind"`
	Instance  string `json:"instance"`
	SessionID string `json:"session_id,omitempty"`
	// PromptID is Claude Code's prompt_id: the same on the prompt, every Stop
	// of its turn and StopFailure, and stamped as promptId on the prompt's
	// transcript record (probe of 2.1.332). "" on builds that send none.
	PromptID string `json:"prompt_id,omitempty"`
	// Transcript and Size: the transcript path the payload named and its size
	// when the hook ran (-1 when it could not be read).
	Transcript string `json:"transcript,omitempty"`
	Size       int64  `json:"size"`
	// Proc is the Claude process that fired the hook (ClaudeProc).
	Proc ClaudeProc `json:"proc"`
	// Text is the Stop payload's last_assistant_message; HasText is set when
	// the payload carried the field at all, so an empty reply is told apart
	// from an absent one.
	Text           string `json:"text,omitempty"`
	HasText        bool   `json:"has_text,omitempty"`
	StopHookActive bool   `json:"stop_hook_active,omitempty"`
	// Sync is set when this Stop hook runs synchronously, so its spool order
	// is the turn's order.
	Sync bool `json:"sync,omitempty"`
	// Prompt is the submitted prompt (capped) and Sender the send envelope's
	// sender it names (PromptSender).
	Prompt string `json:"prompt,omitempty"`
	Sender string `json:"sender,omitempty"`
	// ToolName and ToolInput describe what an attention entry waits on.
	ToolName  string `json:"tool_name,omitempty"`
	ToolInput string `json:"tool_input,omitempty"`
	TSignal   int64  `json:"t_signal"`
	TWrite    int64  `json:"t_write,omitempty"`

	path string
}

// ID is the entry's spool id (its file name), "" before it is written.
func (e TurnSpoolEntry) ID() string {
	if e.path == "" {
		return ""
	}
	return strings.TrimSuffix(filepath.Base(e.path), ".json")
}

// TurnSpoolDir is the spool root.
func TurnSpoolDir() string {
	return runtimeDirOrTemp("turn-spool")
}

func turnSpoolInstanceDir(instanceID string) string {
	return filepath.Join(TurnSpoolDir(), sanitizeInboxName(instanceID))
}

// WriteTurnSpool spools one turn edge and returns its id. It is the hook
// handler's only write for the turn consumer and never blocks on a lock.
func WriteTurnSpool(e TurnSpoolEntry) (string, error) {
	e.Instance = strings.TrimSpace(e.Instance)
	if e.Instance == "" {
		return "", errors.New("turn spool: empty instance id")
	}
	switch e.Kind {
	case TurnKindPrompt, TurnKindStop, TurnKindStopBlocked, TurnKindStopFailure, TurnKindSessionEnd, TurnKindAttention:
	default:
		return "", errors.New("turn spool: unknown kind " + e.Kind)
	}
	e.V = TurnSpoolVersion
	if e.TSignal == 0 {
		e.TSignal = time.Now().UnixMilli()
	}
	e.Text = capBytes(e.Text, turnSpoolTextBytes)
	e.Prompt = capBytes(e.Prompt, turnSpoolPromptBytes)
	e.ToolName = capBytes(e.ToolName, turnSpoolIDBytes)
	e.ToolInput = capBytes(e.ToolInput, turnSpoolToolBytes)
	e.SessionID = capBytes(e.SessionID, turnSpoolIDBytes)
	e.PromptID = capBytes(e.PromptID, turnSpoolIDBytes)
	e.Sender = capBytes(e.Sender, turnSpoolIDBytes)
	e.Transcript = capBytes(e.Transcript, turnSpoolPathBytes)
	e.Proc.ConfigDir = capBytes(e.Proc.ConfigDir, turnSpoolPathBytes)
	e.Proc.Domain = capBytes(e.Proc.Domain, turnSpoolIDBytes)
	e.Proc.Start = capBytes(e.Proc.Start, turnSpoolIDBytes)
	dir := turnSpoolInstanceDir(e.Instance)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if !makeTurnSpoolRoom(dir, e.Kind) {
		commsLog.Warn("turn_spool_full", slog.String("instance", e.Instance), slog.String("kind", e.Kind), slog.Int("cap", turnSpoolMaxFiles))
		return "", errors.New("turn spool: instance spool full; is the notify daemon running?")
	}
	e.TWrite = time.Now().UnixNano()
	data, err := json.Marshal(e)
	if err != nil {
		return "", err
	}
	id := comms.NewID(time.UnixMilli(e.TSignal))
	if err := writeFileDurable(filepath.Join(dir, id+".json"), data, 0o600); err != nil {
		return "", err
	}
	return id, nil
}

// makeTurnSpoolRoom keeps the instance's spool under the hard cap: the oldest
// attention entries go first (a later one replaces them anyway); a turn edge
// is never dropped to make room, so with none left the new entry is refused.
func makeTurnSpoolRoom(dir, kind string) bool {
	names := turnSpoolNames(dir)
	if len(names) < turnSpoolMaxFiles {
		return true
	}
	excess := len(names) - turnSpoolMaxFiles + 1
	for _, name := range names {
		if excess == 0 {
			break
		}
		path := filepath.Join(dir, name)
		data, ok := readTurnSpoolFile(path)
		if !ok {
			continue
		}
		var e TurnSpoolEntry
		if json.Unmarshal(data, &e) == nil && e.Kind == TurnKindAttention {
			_ = os.Remove(path)
			excess--
		}
	}
	if excess == 0 {
		return true
	}
	// A new attention entry is the one to give up when nothing else can.
	return false
}

func turnSpoolNames(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names
}

// turnSpoolHasEntries reports whether the instance has any spooled entry.
func turnSpoolHasEntries(instanceID string) bool {
	return len(turnSpoolNames(turnSpoolInstanceDir(instanceID))) > 0
}

// ReadTurnSpool returns the instance's entries oldest first. A torn, foreign
// or malformed file is removed and logged.
func ReadTurnSpool(instanceID string) []TurnSpoolEntry {
	dir := turnSpoolInstanceDir(instanceID)
	names := turnSpoolNames(dir)
	out := make([]TurnSpoolEntry, 0, len(names))
	for _, name := range names {
		path := filepath.Join(dir, name)
		data, ok := readTurnSpoolFile(path)
		if !ok {
			continue
		}
		var e TurnSpoolEntry
		if json.Unmarshal(data, &e) != nil || e.Kind == "" {
			commsLog.Warn("turn_spool_entry_rejected", slog.String("path", path), slog.String("reason", "malformed"))
			_ = os.Remove(path)
			continue
		}
		e.path = path
		out = append(out, e)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].TSignal != out[j].TSignal {
			return out[i].TSignal < out[j].TSignal
		}
		return out[i].TWrite < out[j].TWrite
	})
	return out
}

// readTurnSpoolFile reads one entry without following a symlink and without
// reading past the size bound (readSpoolFile's rules).
func readTurnSpoolFile(path string) ([]byte, bool) {
	return readSpoolFile(path)
}

// RemoveTurnSpoolEntry deletes one consumed entry.
func RemoveTurnSpoolEntry(e TurnSpoolEntry) {
	if e.path != "" {
		_ = os.Remove(e.path)
	}
}

// PruneTurnSpool removes entries older than turnSpoolTTL under every
// instance, and instance directories left empty. Every expiry is logged.
func PruneTurnSpool(now time.Time) {
	root := TurnSpoolDir()
	dirs, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, d := range dirs {
		if !d.IsDir() || d.Name() == ".locks" {
			continue
		}
		dir := filepath.Join(root, d.Name())
		remaining := 0
		for _, name := range turnSpoolNames(dir) {
			info, err := os.Lstat(filepath.Join(dir, name))
			if err != nil {
				continue
			}
			if now.Sub(info.ModTime()) > turnSpoolTTL {
				commsLog.Warn("turn_spool_expired", slog.String("instance", d.Name()), slog.String("entry", name))
				_ = os.Remove(filepath.Join(dir, name))
				continue
			}
			remaining++
		}
		if remaining == 0 {
			_ = os.Remove(dir) // fails harmlessly while a producer is writing
		}
	}
}

// lockTurnConsumer takes the turn consumer's lock for profile, without
// waiting: one consumer per profile, whatever else holds other locks. The
// lock is released by closing the returned file.
func lockTurnConsumer(profile string) (*os.File, error) {
	dir := filepath.Join(TurnSpoolDir(), ".locks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, sanitizeInboxName(profile)+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, errors.New("turn spool: another daemon process consumes this profile")
	}
	return f, nil
}
