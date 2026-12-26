package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/session"
	"github.com/asheshgoplani/agent-deck/internal/testutil"
)

// An in-pane /new leaves Codex holding the thread it left open beside the new
// one, so the live probe names neither. A send right after /new fenced the
// left thread while its turn opened in the new one; the submitted marker on
// the left thread then refused every send while the new thread's first turn
// ran ("cannot establish exact Codex turn acceptance: unresolved Codex
// submission ...").

const (
	afterNewLeftThread  = "01a0cc56-4444-7531-9a25-c53c0d193753"
	afterNewFreshThread = "01a0cc56-5555-7531-9a25-c53c0d193753"
	afterNewThirdThread = "01a0cc56-6666-7531-9a25-c53c0d193753"
)

func codexTurnRecord(kind, turnID string, at time.Time) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":%q,"turn_id":%q}}`+"\n",
		at.UTC().Format(time.RFC3339Nano), kind, turnID)
}

// writeCodexThreadTurns writes the rollout of a user thread this session owns
// with the given turn records after its header.
func writeCodexThreadTurns(t *testing.T, home, identity, suffix string, inst *session.Instance, records ...string) {
	t.Helper()
	path := filepath.Join(home, "sessions", "2026", "09", suffix, "rollout-test-"+identity+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	body := threadHeader(identity, inst.ID, inst.ProjectPath) + strings.Join(records, "")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// newAfterNewInstance is a Codex row bound to the left thread, whose last turn
// ended an hour ago, and a pane whose Codex holds the left thread and held
// beside it.
func newAfterNewInstance(t *testing.T, profile string, held ...string) (*session.Instance, *session.Storage, string) {
	t.Helper()
	testutil.RequireTmux(t)
	root := t.TempDir()
	home := filepath.Join(root, "codex")
	t.Setenv("CODEX_HOME", home)
	inst, storage := newIssue2549Instance(t, root, profile, "after-new-codex")
	inst.CodexSessionID = afterNewLeftThread
	if err := storage.SaveWithGroups([]*session.Instance{inst}, nil); err != nil {
		t.Fatal(err)
	}
	ago := time.Now().Add(-time.Hour)
	writeCodexThreadTurns(t, home, afterNewLeftThread, "21", inst,
		codexTurnRecord("task_started", "turn-left", ago),
		codexTurnRecord("task_complete", "turn-left", ago.Add(time.Minute)))
	startRotatedCodexPane(t, root, home, inst, afterNewLeftThread, append([]string{afterNewLeftThread}, held...)...)
	if live := inst.LiveCodexThreadID(); live != "" {
		t.Fatalf("harness: live thread %q, want the ambiguous pane /new leaves", live)
	}
	return inst, storage, home
}

// The send right after /new fences the fresh thread, which has no rollout
// yet, and the next send, while that thread's first turn runs, is accepted
// and adopts it.
func TestCodexSendAfterNew_FencesTheFreshThread(t *testing.T) {
	inst, storage, home := newAfterNewInstance(t, "codex_after_new_fresh", afterNewFreshThread)

	guard, err := issue2549Guard(inst, []*session.Instance{inst}, storage)
	if err != nil {
		t.Fatalf("send right after /new refused: %v", err)
	}
	if inst.CodexSessionID != afterNewFreshThread || guard.fence.codexSessionID != afterNewFreshThread || guard.fence.priorTurnGeneration != "" {
		t.Fatalf("send fenced %q at %q (row %q), want the fresh thread %q with no turn yet",
			guard.fence.codexSessionID, guard.fence.priorTurnGeneration, inst.CodexSessionID, afterNewFreshThread)
	}
	if persisted := persistedCodexIdentity(t, storage, inst.ID); persisted != afterNewLeftThread {
		t.Fatalf("an unverified fresh thread was persisted: %q", persisted)
	}
	if err := guard.Prepare(inst.ID, time.Now()); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if err := guard.RecordTransportOutcome(deliverySubmitted, false, time.Now()); err != nil {
		t.Fatalf("record submitted: %v", err)
	}
	guard.Release()

	// The fresh thread's first turn runs; the next CLI process reads the row,
	// which still names the left thread.
	writeCodexThreadTurns(t, home, afterNewFreshThread, "22", inst,
		codexTurnRecord("task_started", "turn-fresh", time.Now()))
	inst.CodexSessionID = afterNewLeftThread

	guard, err = issue2549Guard(inst, []*session.Instance{inst}, storage)
	if err != nil {
		t.Fatalf("send during the fresh thread's first turn refused: %v", err)
	}
	defer guard.Release()
	if want := afterNewFreshThread + ":turn-fresh"; guard.fence.priorTurnGeneration != want {
		t.Fatalf("fence generation = %q, want %q", guard.fence.priorTurnGeneration, want)
	}
	if persisted := persistedCodexIdentity(t, storage, inst.ID); persisted != afterNewFreshThread {
		t.Fatalf("persisted identity = %q, want the fresh thread %q", persisted, afterNewFreshThread)
	}
	if env, _ := inst.GetTmuxSession().GetEnvironment("CODEX_SESSION_ID"); strings.TrimSpace(env) != afterNewFreshThread {
		t.Fatalf("pane CODEX_SESSION_ID = %q, want %q", env, afterNewFreshThread)
	}
	if _, err := session.ReconcileCodexSubmissionMarker(inst.ID, afterNewFreshThread, "", nil); err != nil {
		t.Fatalf("the first send's marker survived its accepted turn: %v", err)
	}
}

// The reported shape: an earlier send left a submitted marker on the left
// thread. With the fresh thread's first turn running, a send must not reach
// that marker.
func TestCodexSendAfterNew_LeftThreadMarkerDoesNotRefuse(t *testing.T) {
	inst, storage, home := newAfterNewInstance(t, "codex_after_new_marker", afterNewFreshThread)
	marker, err := session.PrepareCodexSubmissionMarker(inst.ID, afterNewLeftThread, afterNewLeftThread+":turn-left", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := marker.MarkSubmitted(time.Now()); err != nil {
		t.Fatal(err)
	}
	writeCodexThreadTurns(t, home, afterNewFreshThread, "22", inst,
		codexTurnRecord("task_started", "turn-fresh", time.Now()))

	guard, err := issue2549Guard(inst, []*session.Instance{inst}, storage)
	if err != nil {
		t.Fatalf("send refused while the fresh thread's first turn runs: %v", err)
	}
	defer guard.Release()
	if guard.fence.codexSessionID != afterNewFreshThread {
		t.Fatalf("send fenced %q, want the fresh thread %q", guard.fence.codexSessionID, afterNewFreshThread)
	}
}

// A row already bound to the new thread stays there although the pane still
// holds the left thread open: the left thread's turns are older.
func TestCodexSendAfterNew_BoundFreshThreadDoesNotMoveBack(t *testing.T) {
	inst, storage, home := newAfterNewInstance(t, "codex_after_new_back", afterNewFreshThread)
	now := time.Now()
	writeCodexThreadTurns(t, home, afterNewFreshThread, "22", inst,
		codexTurnRecord("task_started", "turn-fresh", now.Add(-10*time.Minute)),
		codexTurnRecord("task_complete", "turn-fresh", now.Add(-5*time.Minute)))
	inst.CodexSessionID = afterNewFreshThread

	guard, err := issue2549Guard(inst, []*session.Instance{inst}, storage)
	if err != nil {
		t.Fatalf("send refused: %v", err)
	}
	defer guard.Release()
	if inst.CodexSessionID != afterNewFreshThread || guard.fence.codexSessionID != afterNewFreshThread {
		t.Fatalf("row moved back to %q (fence %q), want %q", inst.CodexSessionID, guard.fence.codexSessionID, afterNewFreshThread)
	}
}

// A thread that opens while the bound thread's turn runs (a subagent or
// review thread) is never adopted, nor is one of two other threads.
func TestCodexSendAfterNew_NoSuccessorWithoutEvidence(t *testing.T) {
	t.Run("bound turn running", func(t *testing.T) {
		inst, storage, home := newAfterNewInstance(t, "codex_after_new_running", afterNewFreshThread)
		writeCodexThreadTurns(t, home, afterNewLeftThread, "21", inst,
			codexTurnRecord("task_started", "turn-left", time.Now()))

		guard, err := issue2549Guard(inst, []*session.Instance{inst}, storage)
		if err != nil {
			t.Fatalf("send refused: %v", err)
		}
		defer guard.Release()
		if inst.CodexSessionID != afterNewLeftThread {
			t.Fatalf("a thread opened during the bound turn was adopted: %q", inst.CodexSessionID)
		}
	})
	t.Run("two other threads", func(t *testing.T) {
		inst, storage, _ := newAfterNewInstance(t, "codex_after_new_two", afterNewFreshThread, afterNewThirdThread)

		guard, err := issue2549Guard(inst, []*session.Instance{inst}, storage)
		if err != nil {
			t.Fatalf("send refused: %v", err)
		}
		defer guard.Release()
		if inst.CodexSessionID != afterNewLeftThread {
			t.Fatalf("one of two other threads was adopted: %q", inst.CodexSessionID)
		}
	})
}
