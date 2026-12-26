package session

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

// Codex (0.155+) creates a thread when the composer first appears, but writes
// its rollout only when the first turn starts. Until then the thread's only
// durable trace is the writer lock the live process holds open:
//
//	$CODEX_HOME/thread-writer-locks/<thread-id>.lock
//
// Ephemeral helper threads (thread-title generation) never write a rollout and
// never take a writer lock, so a held lock names a thread that will own the
// rollout.
var codexThreadWriterLockPathRE = regexp.MustCompile(`/thread-writer-locks/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\.lock`)

// codexPaneOpenPaths lists the paths the pane's live Codex processes hold
// open. A non-nil error means the list may be incomplete. Test seam.
var codexPaneOpenPaths = (*Instance).openCodexProcessPaths

// codexPaneProcessPIDs lists the pane's live Codex processes. A non-nil error
// means the list may be incomplete. Test seam.
var codexPaneProcessPIDs = (*Instance).collectCodexProcessCandidates

func (i *Instance) openCodexProcessPaths(pass *StatusUpdatePass) ([]string, error) {
	pids, probeErr := i.collectCodexProcessCandidates(pass)
	var paths []string
	for _, pid := range pids {
		var open []string
		var err error
		if runtime.GOOS == "linux" {
			open, err = procFDLinkTargets(pid)
		} else {
			open, err = procfdOpenVnodePaths(pid)
		}
		paths = append(paths, open...)
		probeErr = errors.Join(probeErr, err)
	}
	return paths, probeErr
}

// procFDLinkTargets lists the targets of /proc/<pid>/fd. Descriptors that
// close mid-scan are skipped.
func procFDLinkTargets(pid int) ([]string, error) {
	fdDir := filepath.Join("/proc", strconv.Itoa(pid), "fd")
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		return nil, err
	}
	var targets []string
	for _, entry := range entries {
		if target, err := os.Readlink(filepath.Join(fdDir, entry.Name())); err == nil {
			targets = append(targets, target)
		}
	}
	return targets, nil
}

// LiveCodexThreadID returns the single Codex thread the pane's live Codex
// process owns, from the rollout and writer lock it holds open under this
// instance's Codex home. It returns "" when the evidence is incomplete or
// names more than one thread (for example after /new, while the old rollout is
// still open), so callers fail closed rather than guess.
func (i *Instance) LiveCodexThreadID() string {
	return i.liveCodexThreadID(nil)
}

func (i *Instance) liveCodexThreadID(pass *StatusUpdatePass) string {
	ids, ok := i.liveCodexThreadIDs(pass)
	if !ok || len(ids) != 1 {
		return ""
	}
	return ids[0]
}

// liveCodexThreadIDs lists every thread the pane's live Codex process holds
// open under this instance's Codex home (rollouts and writer locks), each
// once, in the order first seen. ok is false when the probe is incomplete.
func (i *Instance) liveCodexThreadIDs(pass *StatusUpdatePass) (ids []string, ok bool) {
	if i == nil || !IsCodexCompatible(i.Tool) || !i.CodexRolloutIsResolvableLocally() {
		return nil, false
	}
	paths, err := codexPaneOpenPaths(i, pass)
	if err != nil {
		return nil, false
	}
	lockDir := filepath.Join(ExpandPath(i.getCodexHomeDir()), "thread-writer-locks")
	if resolved, err := filepath.EvalSymlinks(lockDir); err == nil {
		lockDir = resolved
	}
	lockDir += string(filepath.Separator)
	for _, path := range paths {
		id := extractCodexSessionIDFromPath(path)
		if id == "" && strings.HasPrefix(path, lockDir) {
			if m := codexThreadWriterLockPathRE.FindStringSubmatch(path); m != nil {
				id = m[1]
			}
		}
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids, true
}

// codexPaneHoldsThread reports whether the pane's live Codex process holds
// thread id open.
func (i *Instance) codexPaneHoldsThread(id string) bool {
	ids, ok := i.liveCodexThreadIDs(nil)
	return ok && id != "" && slices.Contains(ids, id)
}

// CodexSuccessorThread returns the thread an in-pane /new (or /resume) moved
// this session to while the row still names the thread it left. Codex can keep
// the left thread's rollout open after /new, so the pane holds two threads and
// LiveCodexThreadID names neither; a send bound to the left thread then fenced
// a turn that opened in the new one, and its submission marker refused every
// later send until it aged out.
//
// The successor is the one thread other than the bound one that the pane
// holds open, and only once the bound thread runs no turn: a subagent or
// review thread opens while its parent's turn runs, never after it ended.
// pending reports a successor with no rollout yet (its first turn has not
// started). One with a rollout must verify as this session's user thread and
// its newest turn must have started after the bound thread's last turn ended:
// a row already bound to the new thread never moves back to the left one the
// pane still holds open. Any other evidence (no other thread, more than one,
// an incomplete probe, an unverified or older rollout, a bound turn still
// running or unknowable) returns "".
func (i *Instance) CodexSuccessorThread(maxScanBytes int64) (id string, pending bool) {
	if i == nil || !IsCodexCompatible(i.Tool) || !i.CodexRolloutIsResolvableLocally() {
		return "", false
	}
	bound := strings.TrimSpace(i.CodexSessionID)
	if bound == "" {
		return "", false
	}
	ids, ok := i.liveCodexThreadIDs(nil)
	if !ok {
		return "", false
	}
	successor := ""
	for _, held := range ids {
		if held == bound {
			continue
		}
		if successor != "" {
			return "", false
		}
		successor = held
	}
	if successor == "" {
		return "", false
	}
	boundIdleSince, idle := i.codexBoundIdleSince(maxScanBytes)
	if !idle {
		return "", false
	}
	matches, err := exactCodexRolloutMatches(successor, i.getCodexHomeDir())
	if err != nil {
		return "", false
	}
	if len(matches) == 0 {
		return successor, true
	}
	if i.verifiedCodexThread(successor) == "" {
		return "", false
	}
	path, err := uniqueRegularArtifact(matches, "rollout for "+successor)
	if err != nil {
		return "", false
	}
	turnID, startedAt, _, err := codexNewestTurnSpan(path, maxScanBytes)
	if err != nil || turnID == "" || startedAt.IsZero() || !startedAt.After(boundIdleSince) {
		return "", false
	}
	return successor, false
}

// LiveCodexUserThreadID returns the live thread once its rollout verifies ownership.
func (i *Instance) LiveCodexUserThreadID() string {
	return i.verifiedCodexThread(i.LiveCodexThreadID())
}

// PendingCodexThreadID is a send-lock key only. Never publish it to
// storage or tmux before the first turn supplies ownership evidence.
func (i *Instance) PendingCodexThreadID() string {
	id := i.LiveCodexThreadID()
	if id == "" {
		return ""
	}
	paths, err := exactCodexRolloutMatches(id, i.getCodexHomeDir())
	if err != nil || len(paths) != 0 {
		return ""
	}
	return id
}

// liveCodexBootstrapEvidence reports what the pane's live Codex process says
// about this instance's thread, for the bootstrap paths that would otherwise
// guess from a disk scan. live is true when a Codex process runs in the pane:
// then only the thread it holds open may bind ("" while it owns none yet, or
// when the probe is incomplete or ambiguous). A disk scan at that point can
// only find someone else's rollout, such as a sibling's in the same project,
// since this process has not written one (#2394).
func (i *Instance) liveCodexBootstrapEvidence(pass *StatusUpdatePass) (threadID string, live bool) {
	if i == nil || !IsCodexCompatible(i.Tool) || !i.CodexRolloutIsResolvableLocally() {
		return "", false
	}
	pids, err := codexPaneProcessPIDs(i, pass)
	if len(pids) == 0 {
		return "", false
	}
	if err != nil {
		return "", true // Codex is live but the probe is incomplete: bind nothing
	}
	return i.verifiedCodexThread(i.liveCodexThreadID(pass)), true
}
