package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/asheshgoplani/agent-deck/internal/session"
	"github.com/asheshgoplani/agent-deck/internal/testutil"
)

// An in-pane /new leaves Codex holding the thread it left open beside the new
// one, so the live probe names neither. A send right after /new fenced the
// left thread while its turn opened in the new one; the submitted marker on
// the left thread then refused every send while the new thread's first turn
// ran ("cannot establish exact Codex turn acceptance: unresolved Codex
// submission ...").

// afterNewPane is one test's Codex row and pane. Its thread ids are its own:
// submission markers live in the package's shared agent-deck directory, and a
// marker another test left on a shared id refuses as foreign.
type afterNewPane struct {
	inst    *session.Instance
	storage *session.Storage
	home    string
	left    string
	fresh   string
	third   string
}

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

// newAfterNewPane is a Codex row bound to the left thread, whose last turn
// ended an hour ago, and a pane whose Codex holds the left thread and, beside
// it, the fresh thread and as many more as extra asks.
func newAfterNewPane(t *testing.T, profile string, extra int) afterNewPane {
	t.Helper()
	testutil.RequireTmux(t)
	root := t.TempDir()
	p := afterNewPane{home: filepath.Join(root, "codex"), left: uuid.NewString(), fresh: uuid.NewString(), third: uuid.NewString()}
	t.Setenv("CODEX_HOME", p.home)
	p.inst, p.storage = newIssue2549Instance(t, root, profile, "after-new-codex")
	p.inst.CodexSessionID = p.left
	if err := p.storage.SaveWithGroups([]*session.Instance{p.inst}, nil); err != nil {
		t.Fatal(err)
	}
	ago := time.Now().Add(-time.Hour)
	writeCodexThreadTurns(t, p.home, p.left, "21", p.inst,
		codexTurnRecord("task_started", "turn-left", ago),
		codexTurnRecord("task_complete", "turn-left", ago.Add(time.Minute)))
	held := []string{p.left, p.fresh}
	if extra > 0 {
		held = append(held, p.third)
	}
	startRotatedCodexPane(t, root, p.home, p.inst, p.left, held...)
	if live := p.inst.LiveCodexThreadID(); live != "" {
		t.Fatalf("harness: live thread %q, want the ambiguous pane /new leaves", live)
	}
	return p
}

// The send right after /new fences the fresh thread, which has no rollout
// yet, and the next send, while that thread's first turn runs, is accepted
// and adopts it.
func TestCodexSendAfterNew_FencesTheFreshThread(t *testing.T) {
	p := newAfterNewPane(t, "codex_after_new_fresh", 0)
	inst, storage, home := p.inst, p.storage, p.home

	guard, err := issue2549Guard(inst, []*session.Instance{inst}, storage)
	if err != nil {
		t.Fatalf("send right after /new refused: %v", err)
	}
	if inst.CodexSessionID != p.fresh || guard.fence.codexSessionID != p.fresh || guard.fence.priorTurnGeneration != "" {
		t.Fatalf("send fenced %q at %q (row %q), want the fresh thread %q with no turn yet",
			guard.fence.codexSessionID, guard.fence.priorTurnGeneration, inst.CodexSessionID, p.fresh)
	}
	if persisted := persistedCodexIdentity(t, storage, inst.ID); persisted != p.left {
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
	writeCodexThreadTurns(t, home, p.fresh, "22", inst,
		codexTurnRecord("task_started", "turn-fresh", time.Now()))
	inst.CodexSessionID = p.left

	guard, err = issue2549Guard(inst, []*session.Instance{inst}, storage)
	if err != nil {
		t.Fatalf("send during the fresh thread's first turn refused: %v", err)
	}
	defer guard.Release()
	if want := p.fresh + ":turn-fresh"; guard.fence.priorTurnGeneration != want {
		t.Fatalf("fence generation = %q, want %q", guard.fence.priorTurnGeneration, want)
	}
	if persisted := persistedCodexIdentity(t, storage, inst.ID); persisted != p.fresh {
		t.Fatalf("persisted identity = %q, want the fresh thread %q", persisted, p.fresh)
	}
	if env, _ := inst.GetTmuxSession().GetEnvironment("CODEX_SESSION_ID"); strings.TrimSpace(env) != p.fresh {
		t.Fatalf("pane CODEX_SESSION_ID = %q, want %q", env, p.fresh)
	}
	if _, err := session.ReconcileCodexSubmissionMarker(inst.ID, p.fresh, "", nil); err != nil {
		t.Fatalf("the first send's marker survived its accepted turn: %v", err)
	}
}

// The reported shape: an earlier send left a submitted marker on the left
// thread. With the fresh thread's first turn running, a send must not reach
// that marker.
func TestCodexSendAfterNew_LeftThreadMarkerDoesNotRefuse(t *testing.T) {
	p := newAfterNewPane(t, "codex_after_new_marker", 0)
	inst, storage, home := p.inst, p.storage, p.home
	marker, err := session.PrepareCodexSubmissionMarker(inst.ID, p.left, p.left+":turn-left", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.ClearCodexSubmissionMarker(marker) })
	if err := marker.MarkSubmitted(time.Now()); err != nil {
		t.Fatal(err)
	}
	writeCodexThreadTurns(t, home, p.fresh, "22", inst,
		codexTurnRecord("task_started", "turn-fresh", time.Now()))

	guard, err := issue2549Guard(inst, []*session.Instance{inst}, storage)
	if err != nil {
		t.Fatalf("send refused while the fresh thread's first turn runs: %v", err)
	}
	defer guard.Release()
	if guard.fence.codexSessionID != p.fresh {
		t.Fatalf("send fenced %q, want the fresh thread %q", guard.fence.codexSessionID, p.fresh)
	}
}

// A row already bound to the new thread stays there although the pane still
// holds the left thread open: the left thread's turns are older.
func TestCodexSendAfterNew_BoundFreshThreadDoesNotMoveBack(t *testing.T) {
	p := newAfterNewPane(t, "codex_after_new_back", 0)
	inst, storage, home := p.inst, p.storage, p.home
	now := time.Now()
	writeCodexThreadTurns(t, home, p.fresh, "22", inst,
		codexTurnRecord("task_started", "turn-fresh", now.Add(-10*time.Minute)),
		codexTurnRecord("task_complete", "turn-fresh", now.Add(-5*time.Minute)))
	inst.CodexSessionID = p.fresh

	guard, err := issue2549Guard(inst, []*session.Instance{inst}, storage)
	if err != nil {
		t.Fatalf("send refused: %v", err)
	}
	defer guard.Release()
	if inst.CodexSessionID != p.fresh || guard.fence.codexSessionID != p.fresh {
		t.Fatalf("row moved back to %q (fence %q), want %q", inst.CodexSessionID, guard.fence.codexSessionID, p.fresh)
	}
}

// A thread that opens while the bound thread's turn runs (a subagent or
// review thread) is never adopted, nor is one of two other threads.
func TestCodexSendAfterNew_NoSuccessorWithoutEvidence(t *testing.T) {
	t.Run("bound turn running", func(t *testing.T) {
		p := newAfterNewPane(t, "codex_after_new_running", 0)
		inst, storage, home := p.inst, p.storage, p.home
		writeCodexThreadTurns(t, home, p.left, "21", inst,
			codexTurnRecord("task_started", "turn-left", time.Now()))

		guard, err := issue2549Guard(inst, []*session.Instance{inst}, storage)
		if err != nil {
			t.Fatalf("send refused: %v", err)
		}
		defer guard.Release()
		if inst.CodexSessionID != p.left {
			t.Fatalf("a thread opened during the bound turn was adopted: %q", inst.CodexSessionID)
		}
	})
	t.Run("two other threads", func(t *testing.T) {
		p := newAfterNewPane(t, "codex_after_new_two", 1)
		inst, storage := p.inst, p.storage

		guard, err := issue2549Guard(inst, []*session.Instance{inst}, storage)
		if err != nil {
			t.Fatalf("send refused: %v", err)
		}
		defer guard.Release()
		if inst.CodexSessionID != p.left {
			t.Fatalf("one of two other threads was adopted: %q", inst.CodexSessionID)
		}
	})
}
