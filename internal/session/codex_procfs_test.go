package session

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// useProcessTableFromPS makes the probes read ps and pgrep, as on a host
// without procfs, for fixtures that fake those commands.
func useProcessTableFromPS(t *testing.T) {
	t.Helper()
	saved := hostProcRoot
	hostProcRoot = ""
	t.Cleanup(func() { hostProcRoot = saved })
}

// fixtureProc is one process of a fixture procfs tree.
type fixtureProc struct {
	pid, ppid int
	comm      string
	start     string
	cmdline   string // NUL-separated argv as the kernel stores it
}

// useProcFixture writes procs as a procfs tree, points the probes at it and
// clears the verdict cache. It returns the tree's root.
func useProcFixture(t *testing.T, procs []fixtureProc) string {
	t.Helper()
	root := t.TempDir()
	for _, p := range procs {
		writeFixtureProc(t, root, p)
	}
	saved := hostProcRoot
	hostProcRoot = root
	codexVerdicts.Lock()
	codexVerdicts.m = make(map[codexVerdictKey]bool)
	codexVerdicts.Unlock()
	t.Cleanup(func() { hostProcRoot = saved })
	return root
}

func writeFixtureProc(t *testing.T, root string, p fixtureProc) {
	t.Helper()
	dir := filepath.Join(root, fmt.Sprint(p.pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Fields 3..22 of stat(5); starttime is the last one written.
	stat := fmt.Sprintf("%d (%s) S %d 0 0 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 %s 0 0\n", p.pid, p.comm, p.ppid, p.start)
	for name, content := range map[string]string{"stat": stat, "cmdline": p.cmdline} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestParseProcStatLine(t *testing.T) {
	pid, st, err := parseProcStatLine([]byte("42 (we (ird) name)) S 7 0 0 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 12345 0 0\n"))
	if err != nil {
		t.Fatal(err)
	}
	if pid != 42 || st != (procStat{ppid: 7, comm: "we (ird) name)", start: "12345"}) {
		t.Fatalf("parsed pid %d stat %+v", pid, st)
	}
	for _, bad := range []string{"", "42 S 7", "x (sh) S 7 0", "42 (sh) S 7 0 0", "42 (sh) S -3 0 0 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 5"} {
		if _, _, err := parseProcStatLine([]byte(bad)); err == nil {
			t.Errorf("stat line %q parsed without error", bad)
		}
	}
}

// The procfs table is the one `ps -eo pid=,ppid=` prints: same parent map,
// same walk, same missing-root error; a process gone mid-scan drops out and
// an unparseable stat makes the table incomplete.
func TestReadProcSnapshotMatchesPSTable(t *testing.T) {
	root := useProcFixture(t, []fixtureProc{
		{pid: 10, ppid: 1, comm: "sh", start: "100", cmdline: "/bin/sh\x00"},
		{pid: 11, ppid: 10, comm: "node", start: "101", cmdline: "node\x00codex\x00"},
		{pid: 12, ppid: 11, comm: "codex", start: "102", cmdline: "codex\x00"},
		{pid: 20, ppid: 1, comm: "bash", start: "103", cmdline: "bash\x00"},
	})
	// Gone mid-scan: a directory without stat. Not a process: a file.
	if err := os.MkdirAll(filepath.Join(root, "30"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "self"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	snap, err := readProcSnapshot(root)
	if err != nil || snap.parseErr != nil {
		t.Fatalf("readProcSnapshot: %v / %v", err, snap.parseErr)
	}
	ps, psErr := parsePSParentChildMap([]byte("10 1\n11 10\n12 11\n20 1\n"))
	if psErr != nil {
		t.Fatal(psErr)
	}
	for _, kids := range snap.children {
		slices.Sort(kids)
	}
	if !reflect.DeepEqual(snap.children, ps) {
		t.Fatalf("procfs children %v, ps children %v", snap.children, ps)
	}
	tree, err := walkProcessTreeIn([]int{10, 99}, snap.children, snap.present, snap.parseErr)
	if want := []int{10, 11, 12}; !reflect.DeepEqual(tree, want) {
		t.Fatalf("tree = %v, want %v", tree, want)
	}
	if err == nil || !strings.Contains(err.Error(), "pane pid 99 missing from ps process table") {
		t.Fatalf("missing root error = %v", err)
	}

	writeFixtureProc(t, root, fixtureProc{pid: 40, ppid: 1, comm: "sh", start: "x"})
	if err := os.WriteFile(filepath.Join(root, "40", "stat"), []byte("40 sh S"), 0o600); err != nil {
		t.Fatal(err)
	}
	snap, err = readProcSnapshot(root)
	if err != nil || snap.parseErr == nil {
		t.Fatalf("unparseable stat must make the table incomplete: %v / %v", err, snap.parseErr)
	}
	if _, err := readProcSnapshot(filepath.Join(root, "absent")); err == nil {
		t.Fatal("an unlistable procfs root must fail the snapshot")
	}
}

// argv reads as `ps -o args=` prints it.
func TestReadProcArgsMatchesPSArgs(t *testing.T) {
	root := useProcFixture(t, []fixtureProc{
		{pid: 10, ppid: 1, comm: "node", start: "1", cmdline: "node\x00/opt/Tools Dir/codex\x00--yolo\x00\x00"},
		{pid: 11, ppid: 1, comm: "codex", start: "2", cmdline: ""},
	})
	if got, _ := readProcArgs(root, 10, "node"); got != "node /opt/Tools Dir/codex --yolo" {
		t.Errorf("args = %q", got)
	}
	if got, _ := readProcArgs(root, 11, "codex"); got != "[codex]" {
		t.Errorf("args without argv = %q, want [codex]", got)
	}
	if _, err := readProcArgs(root, 12, "x"); err == nil {
		t.Error("args of a missing pid read without error")
	}
}

// The verdict is read once per incarnation: an unchanged process costs no
// argv read, a reused pid (new start) or an exec (new comm) reads again, and
// a gone process is an error, never a "not Codex".
func TestProcCodexVerdictCachedPerIncarnation(t *testing.T) {
	root := useProcFixture(t, []fixtureProc{
		{pid: 10, ppid: 1, comm: "codex", start: "100", cmdline: "codex\x00--yolo\x00"},
	})
	cmdline := filepath.Join(root, "10", "cmdline")
	verdict := func() (bool, error) { return isLikelyCodexProcessPID(10) }

	if got, err := verdict(); err != nil || !got {
		t.Fatalf("first verdict = %v, %v; want true", got, err)
	}
	if err := os.Remove(cmdline); err != nil {
		t.Fatal(err)
	}
	if got, err := verdict(); err != nil || !got {
		t.Fatalf("unchanged process re-read its argv: %v, %v", got, err)
	}

	// Same pid, new incarnation: argv is read again (and is now missing).
	writeFixtureProc(t, root, fixtureProc{pid: 10, ppid: 1, comm: "codex", start: "200", cmdline: "codex\x00"})
	if err := os.Remove(cmdline); err != nil {
		t.Fatal(err)
	}
	if _, err := verdict(); err == nil || !strings.Contains(err.Error(), "codex process probe: inspect pid 10") {
		t.Fatalf("reused pid used a cached verdict: %v", err)
	}

	// Same incarnation after an exec: comm changed, so argv is read again.
	writeFixtureProc(t, root, fixtureProc{pid: 10, ppid: 1, comm: "bash", start: "200", cmdline: "bash\x00"})
	if got, err := verdict(); err != nil || got {
		t.Fatalf("exec'd process verdict = %v, %v; want false", got, err)
	}

	if _, err := isLikelyCodexProcessPID(11); err == nil {
		t.Fatal("a missing pid must not be reported as a non-Codex process")
	}
}

// psProcFixture mirrors psSnapshotFixture's process table as a procfs tree.
func psProcFixture(t *testing.T, n int) {
	t.Helper()
	var procs []fixtureProc
	for j := 0; j < n; j++ {
		procs = append(procs, fixtureProc{pid: 99990000 + j, ppid: 1, comm: "sh", start: "1",
			cmdline: fmt.Sprintf("/bin/sh\x00-c\x00 agent  wrapper %d\x00", j)})
		if j%2 == 1 {
			procs = append(procs, fixtureProc{pid: 99991000 + j, ppid: 99990000 + j, comm: "CODEX", start: "2",
				cmdline: "/opt/Tools Dir/CODEX\x00--yolo\x00"})
		}
	}
	useProcFixture(t, procs)
}

// With procfs, a status pass spawns no ps or pgrep and binds the rows as
// the ps snapshot does; a second pass reads no argv at all.
func TestStatusPassProcfsSpawnsNoPS(t *testing.T) {
	const n = 8
	_, calls := psSnapshotFixture(t, n)
	psProcFixture(t, n)
	rows, rollouts := psSnapshotRows(t, n)

	runStatusPass(t, rows)
	if got := readCalls(t, calls); len(got) != 0 {
		t.Errorf("ps/pgrep calls with procfs = %v, want none", got)
	}
	checkPassBindings(t, rows, rollouts)

	codexVerdicts.Lock()
	cached := len(codexVerdicts.m)
	codexVerdicts.Unlock()
	if cached == 0 {
		t.Fatal("status pass cached no Codex verdicts")
	}
	for j := 0; j < n; j++ {
		for _, pid := range []int{99990000 + j, 99991000 + j} {
			_ = os.Remove(filepath.Join(hostProcRoot, fmt.Sprint(pid), "cmdline"))
		}
	}
	next, nextRollouts := psSnapshotRows(t, n)
	runStatusPass(t, next)
	if got := readCalls(t, calls); len(got) != 0 {
		t.Errorf("ps/pgrep calls on a second pass = %v, want none", got)
	}
	checkPassBindings(t, next, nextRollouts)
}

// A pane pid missing from the table (started after the pass's snapshot, or
// gone) keeps the pid itself and no error, as the pgrep walk does, and
// spawns nothing.
func TestPaneTreeProcfsMissingPanePIDKeepsPID(t *testing.T) {
	_, calls := psSnapshotFixture(t, 2)
	useProcFixture(t, []fixtureProc{{pid: 1, ppid: 0, comm: "init", start: "1", cmdline: "init\x00"}})
	rows, _ := psSnapshotRows(t, 2)
	for _, pass := range []*StatusUpdatePass{nil, {}} {
		pids, err := rows[1].collectTmuxPaneProcessTreePIDs(pass)
		if err != nil || !reflect.DeepEqual(pids, []int{99990001}) {
			t.Errorf("pass %v: pane tree = %v, %v; want [99990001], nil", pass != nil, pids, err)
		}
	}
	if got := readCalls(t, calls); len(got) != 0 {
		t.Errorf("ps/pgrep calls = %v, want none", got)
	}
}
