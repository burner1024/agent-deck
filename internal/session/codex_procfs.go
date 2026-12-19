package session

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
)

// hostProcRoot is the procfs root the pane-tree and Codex probes read on
// Linux, so a status pass spawns no ps or pgrep. "" means no procfs (macOS, or
// a Linux host without /proc mounted): the probes ask ps and pgrep as before.
// A var for tests, which point it at a fixture tree or clear it to exercise
// the ps path.
var hostProcRoot = defaultHostProcRoot()

func defaultHostProcRoot() string {
	if runtime.GOOS != "linux" {
		return ""
	}
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		return ""
	}
	return "/proc"
}

// procStat is the part of /proc/<pid>/stat the probes use. start (field 22,
// clock ticks since boot) and comm together name one incarnation of a pid: a
// reused pid has another start, and an exec changes comm in the common case.
type procStat struct {
	ppid  int
	comm  string
	start string
}

// parseProcStatLine parses one /proc/<pid>/stat line. comm may hold spaces and
// ')' itself, so the fields after it are split from the LAST ')'.
func parseProcStatLine(data []byte) (pid int, st procStat, err error) {
	line := string(data)
	open := strings.IndexByte(line, '(')
	closeIdx := strings.LastIndexByte(line, ')')
	if open < 0 || closeIdx < open {
		return 0, procStat{}, fmt.Errorf("malformed stat line %q", line)
	}
	pid, err = strconv.Atoi(strings.TrimSpace(line[:open]))
	if err != nil || pid <= 0 {
		return 0, procStat{}, fmt.Errorf("invalid pid in stat line %q", line)
	}
	// Field N of stat(5) is rest[N-3]: ppid is field 4, starttime field 22.
	rest := strings.Fields(line[closeIdx+1:])
	const ppidIdx, startIdx = 1, 19
	if len(rest) <= startIdx {
		return 0, procStat{}, fmt.Errorf("stat line for pid %d has %d fields after comm, need %d", pid, len(rest), startIdx+1)
	}
	ppid, err := strconv.Atoi(rest[ppidIdx])
	if err != nil || ppid < 0 {
		return 0, procStat{}, fmt.Errorf("invalid parent pid %q in stat line for pid %d", rest[ppidIdx], pid)
	}
	return pid, procStat{ppid: ppid, comm: line[open+1 : closeIdx], start: rest[startIdx]}, nil
}

// readProcStat reads and parses root/<pid>/stat.
func readProcStat(root string, pid int) (procStat, error) {
	data, err := os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "stat"))
	if err != nil {
		return procStat{}, err
	}
	got, st, err := parseProcStatLine(data)
	if err != nil {
		return procStat{}, err
	}
	if got != pid {
		return procStat{}, fmt.Errorf("stat for pid %d names pid %d", pid, got)
	}
	return st, nil
}

// readProcSnapshot reads the process table from root/*/stat: the same
// pid/ppid table `ps -eo pid=,ppid=` prints, plus each pid's start and comm
// for the Codex verdict cache. argv is not read here; it is read per pid on a
// cache miss (procCodexVerdict). A process that exits mid-scan drops out, as
// it would from ps; a stat line that does not parse makes the snapshot
// incomplete (parseErr), as a malformed ps row does. A non-nil error means
// root could not be listed at all.
func readProcSnapshot(root string) (*processSnapshot, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("codex process probe: read %s: %w", root, err)
	}
	snap := &processSnapshot{
		children: make(map[int][]int),
		present:  make(map[int]bool),
		stats:    make(map[int]procStat, len(entries)),
		procRoot: root,
	}
	for _, entry := range entries {
		pid, convErr := strconv.Atoi(entry.Name())
		if convErr != nil || pid <= 0 || !entry.IsDir() {
			continue
		}
		data, readErr := os.ReadFile(filepath.Join(root, entry.Name(), "stat"))
		if readErr != nil {
			continue // exited mid-scan
		}
		got, st, parseErr := parseProcStatLine(data)
		if parseErr == nil && got != pid {
			parseErr = fmt.Errorf("stat for pid %d names pid %d", pid, got)
		}
		if parseErr != nil {
			snap.parseErr = errors.Join(snap.parseErr, fmt.Errorf("codex process probe: %w", parseErr))
			continue
		}
		snap.children[st.ppid] = append(snap.children[st.ppid], pid)
		snap.present[pid] = true
		snap.stats[pid] = st
	}
	return snap, nil
}

// readProcArgs returns pid's argv as `ps -o args=` prints it: the arguments
// joined by spaces, or "[comm]" when the process has no argv (a zombie or a
// kernel thread).
func readProcArgs(root string, pid int, comm string) (string, error) {
	data, err := os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return "", err
	}
	data = bytes.TrimRight(data, "\x00")
	if len(data) == 0 {
		return "[" + comm + "]", nil
	}
	return string(bytes.ReplaceAll(data, []byte{0}, []byte{' '})), nil
}

// codexVerdictKey names one incarnation of a pid under one procfs root.
type codexVerdictKey struct {
	root  string
	pid   int
	start string
	comm  string
}

// codexVerdictCacheMax bounds the cache; past it the cache starts over. A
// host has far fewer live pane processes than this.
const codexVerdictCacheMax = 4096

// codexVerdicts caches isCodexArgs per process incarnation across status
// passes, so a pane whose processes have not changed costs no argv reads.
var codexVerdicts = struct {
	sync.Mutex
	m map[codexVerdictKey]bool
}{m: make(map[codexVerdictKey]bool)}

// procCodexVerdict reports whether pid's argv names Codex, reading
// root/<pid>/cmdline only when the incarnation (pid, start, comm) has no
// cached verdict. st is the pid's stat from a snapshot, or nil to read it.
// Errors carry the same prefix as the ps probe's.
func procCodexVerdict(root string, pid int, st *procStat) (bool, error) {
	if st == nil {
		read, err := readProcStat(root, pid)
		if err != nil {
			return false, fmt.Errorf("codex process probe: inspect pid %d: %w", pid, err)
		}
		st = &read
	}
	key := codexVerdictKey{root: root, pid: pid, start: st.start, comm: st.comm}
	codexVerdicts.Lock()
	verdict, ok := codexVerdicts.m[key]
	codexVerdicts.Unlock()
	if ok {
		return verdict, nil
	}
	args, err := readProcArgs(root, pid, st.comm)
	if err != nil {
		return false, fmt.Errorf("codex process probe: inspect pid %d: %w", pid, err)
	}
	verdict = isCodexArgs(args)
	codexVerdicts.Lock()
	if len(codexVerdicts.m) >= codexVerdictCacheMax {
		codexVerdicts.m = make(map[codexVerdictKey]bool)
	}
	codexVerdicts.m[key] = verdict
	codexVerdicts.Unlock()
	return verdict, nil
}

// walkProcSnapshotFrom returns rootPIDs and their descendants in snap,
// keeping a root the snapshot lacks, as the pgrep walk does (pgrep -P of a
// missing pid lists no children).
func walkProcSnapshotFrom(rootPIDs []int, snap *processSnapshot) []int {
	present := make(map[int]bool, len(rootPIDs))
	for _, pid := range rootPIDs {
		present[pid] = true
	}
	var all []int
	seen := make(map[int]bool)
	for _, rootPID := range rootPIDs {
		tree, _ := walkProcessTreeIn([]int{rootPID}, snap.children, present, nil)
		for _, pid := range tree {
			if !seen[pid] {
				seen[pid] = true
				all = append(all, pid)
			}
		}
	}
	return all
}
