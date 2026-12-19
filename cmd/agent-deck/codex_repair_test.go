package main

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCodexRepairSharedDirectory(t *testing.T) {
	e := newIssue2530Env(t)
	home, project := filepath.Join(e.root, "codex"), filepath.Join(e.root, "proj")
	e.env = append(e.env, "CODEX_HOME="+home)
	add := func(title string) string {
		t.Helper()
		var added struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(e.cli("add", "-t", title, "-c", "codex", "--json", project)), &added); err != nil || added.ID == "" {
			t.Fatalf("add %s: %v", title, err)
		}
		return added.ID
	}
	a, b := add("worker-a"), add("worker-b")
	const own = "11111111-2222-4333-8444-555555555551"
	const sibling = "11111111-2222-4333-8444-555555555552"
	writeOwnedThread(t, home, own, "21", a, project)
	writeOwnedThread(t, home, sibling, "21", b, project)
	e.cli("session", "set", a, "codex-session-id", own)
	cmd := exec.Command(e.bin, "-p", issue2530Profile, "session", "set", a, "codex-session-id", sibling)
	cmd.Env = e.env
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), a) {
		t.Fatalf("sibling repair: %v %s", err, out)
	}
	var shown struct {
		Thread string `json:"codex_session_id"`
	}
	if err := json.Unmarshal([]byte(e.cli("session", "show", a, "--json")), &shown); err != nil || shown.Thread != own {
		t.Fatalf("binding after rejected repair: %q, %v", shown.Thread, err)
	}
	// Simulate a bad stored binding without opening the database.
	foreign := filepath.Join(e.root, "foreign")
	writeOwnedThread(t, home, own, "21", a, foreign)
	cmd = exec.Command(e.bin, "-p", issue2530Profile, "session", "restart", "--force", a)
	cmd.Env = e.env
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), project) || !strings.Contains(string(out), foreign) {
		t.Fatalf("forced restart: %v %s", err, out)
	}
}
