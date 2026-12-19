package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/asheshgoplani/agent-deck/internal/session"
)

// Issue #2683: Claude Code's agent-view supervisor and its pre-spawned
// bg-spare workers keep the environment of the pane that first started them,
// AGENTDECK_INSTANCE_ID included. A conversation later backgrounded from a
// DIFFERENT pane runs in that worker, so its hooks name the wrong instance.
// Credit these hooks to the pane that parked the job when it can be found.

// maxBgWorkerAncestorHops bounds the walk from the hook process up to the
// Claude process that fired it (the hook may run under an intermediate shell).
const maxBgWorkerAncestorHops = 3

// backgroundWorker reports whether this hook was fired by a Claude
// background/supervisor worker.
//
// The nearest ancestor with a ~/.claude/sessions/<pid>.json record that names
// a kind is authoritative: kind "bg" requires a parking owner, any other kind (the
// pane's own foreground Claude) credits it, even when CLAUDE_JOB_DIR is set.
// CLAUDE_JOB_DIR alone can leak into a pane through its tmux server's
// environment, and treating it as proof would drop every hook on that server.
// It is only consulted when no such record is found (e.g. /proc is missing,
// or the worker wrote none).
func (p claudeHookProcess) backgroundWorker() bool {
	if p.Found && p.Rec.Kind != "" {
		return p.Rec.Kind == "bg"
	}
	return strings.TrimSpace(os.Getenv("CLAUDE_JOB_DIR")) != ""
}

// nearestClaudeAncestorKind walks up from pid (at most
// maxBgWorkerAncestorHops processes) and returns the kind recorded in the first
// ~/.claude/sessions/<pid>.json that carries one.
func nearestClaudeAncestorKind(pid int) (string, bool) {
	p := inspectClaudeProcessFrom(pid)
	if !p.Found || p.Rec.Kind == "" {
		return "", false
	}
	return p.Rec.Kind, true
}

func (p claudeHookProcess) parkingInstance() (string, string) {
	jobID := p.Rec.JobID
	if !p.Found || p.Rec.Kind == "" {
		if jobDir := strings.TrimSpace(os.Getenv("CLAUDE_JOB_DIR")); jobDir != "" {
			jobID = filepath.Base(jobDir)
		}
	}
	return jobParkingInstance(claudeRecordsDirs(), jobID)
}

func hookClaudeInstance(instanceID string) (string, string) {
	proc := inspectClaudeHookProcess()
	if proc.backgroundWorker() {
		return proc.parkingInstance()
	}
	if proc.foreignReason(false) != "" {
		return "", ""
	}
	return instanceID, ""
}

// jobParkingInstance resolves the instance whose tmux session parks jobID.
// The tmux field reads "<session>:@<window>.%<pane>". No state database is
// opened unless a non-bg record parks the job. All existing profiles are
// searched read-only because the worker's inherited profile can be stale.
func jobParkingInstance(dirs []string, jobID string) (string, string) {
	if jobID == "" || jobID == "." || jobID == ".." || jobID == string(filepath.Separator) {
		return "", ""
	}
	var parkedIn []string
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			stem, ok := strings.CutSuffix(entry.Name(), ".json")
			if !ok {
				continue
			}
			pid, err := strconv.Atoi(stem)
			if err != nil || pid <= 0 {
				continue
			}
			rec, state := readLiveClaudeRecord([]string{dir}, pid)
			if state == recordNone || rec.Kind == "" || rec.Kind == "bg" || rec.ParkedJobID != jobID {
				continue
			}
			if name, _, ok := strings.Cut(rec.Tmux, ":"); ok && name != "" {
				parkedIn = append(parkedIn, name)
			}
		}
	}
	if len(parkedIn) == 0 {
		return "", ""
	}
	effectiveProfile, err := session.ResolveProfileForStorage("")
	if err != nil {
		return "", ""
	}
	profiles := []string{effectiveProfile}
	if others, err := session.ListProfiles(); err == nil {
		for _, profile := range others {
			if profile != effectiveProfile {
				profiles = append(profiles, profile)
			}
		}
	}
	for _, profile := range profiles {
		id := parkingInstanceInProfile(profile, parkedIn)
		if id != "" && validInstanceID.MatchString(id) && !strings.Contains(id, "..") {
			return id, profile
		}
	}
	return "", ""
}

func parkingInstanceInProfile(profile string, tmuxNames []string) string {
	storage, err := session.NewLiveReadOnlyStorageWithProfile(profile)
	if err != nil {
		return ""
	}
	defer storage.Close() // Read-only lookup; there are no writes to flush.
	for _, name := range tmuxNames {
		if id, err := storage.GetDB().LoadInstanceIDByTmuxSession(name); err == nil && id != "" {
			return id
		}
	}
	return ""
}

// scrubClaudeJobDirForCommand removes CLAUDE_JOB_DIR from this process's
// environment before any tmux command can run (#2683), so a tmux server that
// agent-deck starts from inside a Claude background job never carries it into
// its panes. The hook handler keeps it: it is one of its bg-worker signals,
// and every tmux exec it makes goes through the filtered tmux spawn env.
func scrubClaudeJobDirForCommand(args []string) {
	if len(args) > 0 && (args[0] == "hook-handler" || (len(args) > 1 && args[0] == "trace" && args[1] == "hook")) {
		return
	}
	_ = os.Unsetenv("CLAUDE_JOB_DIR")
}

// maxHookMarkerBytes bounds a drop marker's read: it holds one validated
// session id (or a fixed tag).
const maxHookMarkerBytes = 512

// markerSessionTag is what a drop marker stores for sessionID: the id itself
// when it is a well-formed token, else a fixed tag, so raw untrusted bytes
// never reach the file and the dedup compare stays bounded.
func markerSessionTag(sessionID string) string {
	if validHookSessionID(sessionID) {
		return sessionID
	}
	if sessionID == "" {
		return "-"
	}
	return "invalid"
}

// writeDropMarkerOnce reports whether the marker at path already names tag;
// when it does not, it records tag and returns false. The write never follows
// a symlink and leaves the file 0600 at most (session.WriteHookMarker).
func writeDropMarkerOnce(path, tag string) (seen bool) {
	if existing, err := session.ReadHookMarker(path, maxHookMarkerBytes); err == nil && strings.TrimSpace(string(existing)) == tag {
		return true
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		hookHandlerLog.Warn("hook_marker_write_failed", "error", err.Error())
		return false
	}
	if err := session.WriteHookMarker(path, []byte(tag)); err != nil {
		hookHandlerLog.Warn("hook_marker_write_failed", "error", err.Error())
	}
	return false
}

// logBgWorkerHookDropOnce records one session-id lifecycle reject per
// (instance, worker session), so a busy worker does not flood the log.
func logBgWorkerHookDropOnce(instanceID, sessionID, event string) {
	logHookDropOnce(instanceID, sessionID, event, "claude", session.BgWorkerDroppedSuffix, "hook_from_background_worker")
}

func logHookDropOnce(instanceID, sessionID, event, tool, marker, reason string) {
	tag := markerSessionTag(sessionID)
	markerPath := filepath.Join(getHooksDir(), filepath.Base(instanceID)+marker)
	if writeDropMarkerOnce(markerPath, tag) {
		return
	}
	_ = session.WriteSessionIDLifecycleEvent(session.SessionIDLifecycleEvent{
		InstanceID: instanceID,
		Tool:       tool,
		Action:     "reject",
		Source:     "hook_payload",
		Candidate:  tag,
		Reason:     reason,
		HookEvent:  event,
	})
}

// logForeignClaudeHookOnce records one session-id lifecycle line per
// (instance, session, reason) when a hook is dropped as another Claude's, or
// kept from the inbox because it is not proven the pane's own (#3617), so a
// chatty `claude -p` child does not flood the log.
func logForeignClaudeHookOnce(instanceID, sessionID, action, reason, bound, event string) {
	tag := markerSessionTag(sessionID)
	markerPath := filepath.Join(getHooksDir(), filepath.Base(instanceID)+session.ForeignClaudeHookSuffix)
	if writeDropMarkerOnce(markerPath, reason+" "+tag) {
		return
	}
	_ = session.WriteSessionIDLifecycleEvent(session.SessionIDLifecycleEvent{
		InstanceID: instanceID,
		Tool:       "claude",
		Action:     action,
		Source:     "hook_payload",
		OldID:      bound,
		Candidate:  tag,
		Reason:     reason,
		HookEvent:  event,
	})
}
