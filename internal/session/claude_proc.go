package session

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/asheshgoplani/agent-deck/internal/procowner"
)

// ClaudeProc identifies the Claude Code process that fired a hook: the
// nearest ancestor of the hook that owns a <config>/sessions/<pid>.json
// record (Claude writes one per process). The turn consumer counts a hooked
// child's edges only when they come from the pane's own Claude, and closes an
// open turn when that process is gone.
type ClaudeProc struct {
	PID int `json:"pid,omitempty"`
	// Start is the process's start identity as the prober reads it (Linux:
	// /proc/<pid>/stat field 22; macOS: ps lstart), recorded at hook time.
	Start string `json:"start,omitempty"`
	// Domain is the record's pidDomain: which PID namespace the PID belongs
	// to. A PID from another namespace (a container) cannot be checked here.
	Domain string `json:"domain,omitempty"`
	// Kind is the record's kind (interactive, bg, ...).
	Kind string `json:"kind,omitempty"`
	// ConfigDir is the Claude config dir whose sessions/ holds the record.
	ConfigDir string `json:"config_dir,omitempty"`
	// Nested is set when another Claude process is an ancestor of this one:
	// a `claude -p` run from inside the pane's Claude (it inherits the
	// pane's AGENTDECK_INSTANCE_ID), never the pane's own turn.
	Nested bool `json:"nested,omitempty"`
}

// claudeNestedMaxHops bounds the walk above the Claude process that looks
// for an enclosing Claude (a Bash tool's shell, its parents, the Claude).
const claudeNestedMaxHops = 8

// claudeProcMaxHops bounds the walk from the hook process up to the Claude
// process that fired it (the hook may run under an intermediate shell). On
// macOS only the direct parent can be read (no /proc), so the walk stops there.
const claudeProcMaxHops = 3

// claudeProcProber is the process prober (a seam for tests).
var claudeProcProber = procowner.NewProber

// ClaudeConfigDirForHook returns the Claude config dir a hook runs under:
// CLAUDE_CONFIG_DIR, else ~/.claude.
func ClaudeConfigDirForHook() string {
	if dir := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude")
}

type claudePIDRecord struct {
	PID       int    `json:"pid"`
	ProcStart string `json:"procStart"`
	PIDDomain string `json:"pidDomain"`
	Kind      string `json:"kind"`
}

func readClaudePIDRecord(configDir string, pid int) (claudePIDRecord, bool) {
	if configDir == "" || pid <= 1 {
		return claudePIDRecord{}, false
	}
	data, err := os.ReadFile(filepath.Join(configDir, "sessions", strconv.Itoa(pid)+".json"))
	if err != nil {
		return claudePIDRecord{}, false
	}
	var rec claudePIDRecord
	if json.Unmarshal(data, &rec) != nil {
		return claudePIDRecord{}, false
	}
	return rec, true
}

// FindClaudeProc walks up from pid (at most claudeProcMaxHops processes) to
// the first process with a sessions record under configDir. ok is false when
// none is found; the PID is then unusable and the consumer falls back to the
// pane rule.
func FindClaudeProc(pid int, configDir string) (ClaudeProc, bool) {
	prober := claudeProcProber()
	for hop := 0; hop < claudeProcMaxHops && pid > 1; hop++ {
		if rec, ok := readClaudePIDRecord(configDir, pid); ok {
			proc := ClaudeProc{PID: pid, Domain: strings.TrimSpace(rec.PIDDomain), Kind: strings.TrimSpace(rec.Kind), ConfigDir: configDir}
			if info, err := prober.Inspect(pid); err == nil {
				proc.Start = info.StartID
				proc.Nested = enclosedByClaude(prober, info.PPID, configDir)
			}
			return proc, true
		}
		info, err := prober.Inspect(pid)
		if err != nil || runtime.GOOS != "linux" {
			return ClaudeProc{}, false
		}
		pid = info.PPID
	}
	return ClaudeProc{}, false
}

// enclosedByClaude walks up from pid looking for a process with a sessions
// record under configDir.
func enclosedByClaude(prober procowner.Prober, pid int, configDir string) bool {
	for hop := 0; hop < claudeNestedMaxHops && pid > 1; hop++ {
		if _, ok := readClaudePIDRecord(configDir, pid); ok {
			return true
		}
		info, err := prober.Inspect(pid)
		if err != nil {
			return false
		}
		pid = info.PPID
	}
	return false
}

var (
	localPIDDomainOnce sync.Once
	localPIDDomainVal  string
)

// localPIDDomain is this process's pidDomain in Claude's format
// ("linux:<machine-id>:pid:[<inode>]"), or "" where it cannot be built.
func localPIDDomain() string {
	localPIDDomainOnce.Do(func() {
		if runtime.GOOS != "linux" {
			return
		}
		mid, err := os.ReadFile("/etc/machine-id")
		if err != nil {
			return
		}
		ns, err := os.Readlink("/proc/self/ns/pid")
		if err != nil {
			return
		}
		localPIDDomainVal = "linux:" + strings.TrimSpace(string(mid)) + ":" + ns
	})
	return localPIDDomainVal
}

// Usable reports whether this daemon can check the PID: it was found, and it
// lives in this PID namespace. On Linux the record's domain must equal this
// one's; elsewhere a Linux domain (a container on a Mac) is foreign.
func (p ClaudeProc) Usable() bool {
	if p.PID <= 1 {
		return false
	}
	if p.Domain == "" {
		return true // a Claude that records none: same host is the only case seen
	}
	if local := localPIDDomain(); local != "" {
		return p.Domain == local
	}
	return !strings.HasPrefix(p.Domain, "linux:")
}

// procLiveness is what a liveness check found.
type procLiveness int

const (
	claudeProcAlive procLiveness = iota
	claudeProcGone
	claudeProcUnknown // the prober could not tell; check again next poll
)

// Liveness checks a usable PID: gone when no process has it, or when the one
// that has it started at another time (a reused PID).
func (p ClaudeProc) Liveness() procLiveness {
	info, err := claudeProcProber().Inspect(p.PID)
	switch {
	case errors.Is(err, procowner.ErrNoProcess):
		return claudeProcGone
	case err != nil:
		return claudeProcUnknown
	case p.Start != "" && info.StartID != p.Start:
		return claudeProcGone
	}
	return claudeProcAlive
}

// paneClaudeProcs returns the pane's own Claude processes: descendants of
// the pane's root process that own a sessions record under configDir and
// have no such process between them and the root. A nested `claude -p` run
// from inside the pane's Claude is not one. ok is false when the pane's
// process tree cannot be read.
func paneClaudeProcs(panePID int, configDir string) (map[int]bool, bool) {
	prober := claudeProcProber()
	root, err := prober.Inspect(panePID)
	if errors.Is(err, procowner.ErrNoProcess) {
		return map[int]bool{}, true
	}
	if err != nil {
		return nil, false
	}
	procs, err := prober.Descendants(root)
	if err != nil {
		return nil, false
	}
	parent := map[int]int{root.PID: 0}
	for _, p := range procs {
		parent[p.PID] = p.PPID
	}
	isClaude := func(pid int) bool {
		rec, ok := readClaudePIDRecord(configDir, pid)
		return ok && rec.Kind != "bg"
	}
	own := map[int]bool{}
	for _, p := range append([]procowner.ProcInfo{root}, procs...) {
		if !isClaude(p.PID) {
			continue
		}
		nested := false
		for up := parent[p.PID]; up > 0 && up != p.PID; up = parent[up] {
			if isClaude(up) {
				nested = true
				break
			}
			if up == root.PID {
				break
			}
		}
		if !nested {
			own[p.PID] = true
		}
	}
	return own, true
}
