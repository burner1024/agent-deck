package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A relaunched Codex pane can drop a submitted send: the sender saw the
// composer take Enter and marked the attempt submitted, but Codex, idle since
// its last turn ended, never opened a turn for it. The marker then refused
// every later send with "unresolved Codex submission ... manually remove" until
// an operator removed it, because its generation never moved and no running
// turn took the input up.
//
// The timeline below is the observed one: the last turn ended, the pane was
// relaunched (thread_settings_applied), the send was submitted two minutes
// later, and queued sends retried hours after that.
var (
	unacceptedTurnStart   = time.Date(2026, 12, 25, 15, 41, 10, 0, time.UTC)
	unacceptedTurnEnd     = time.Date(2026, 12, 25, 15, 49, 2, 0, time.UTC)
	unacceptedRelaunch    = time.Date(2026, 12, 26, 3, 36, 48, 0, time.UTC)
	unacceptedMarkerAt    = time.Date(2026, 12, 26, 3, 38, 45, 0, time.UTC)
	unacceptedRetryAt     = time.Date(2026, 12, 26, 6, 18, 0, 0, time.UTC)
	unacceptedQuietWindow = 10 * time.Minute
)

func unacceptedTurnEndRecord(kind, turnID string, at time.Time) string {
	return `{"timestamp":"` + issue2836Stamp(at) + `","type":"event_msg","payload":{"type":"` + kind + `","turn_id":"` + turnID + `"}}`
}

func unacceptedSettingsRecord(at time.Time) string {
	return `{"timestamp":"` + issue2836Stamp(at) + `","type":"event_msg","payload":{"type":"thread_settings_applied"}}`
}

func writeUnacceptedRollout(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// The observed rollout: the prior turn, its end, then only the relaunch.
func observedUnacceptedRollout(t *testing.T) string {
	return writeUnacceptedRollout(t,
		issue2836TurnStart("turn-prior", unacceptedTurnStart),
		issue2836UserItem("turn-prior", unacceptedTurnStart.Add(time.Second)),
		unacceptedTurnEndRecord("task_complete", "turn-prior", unacceptedTurnEnd),
		unacceptedSettingsRecord(unacceptedRelaunch),
	)
}

func unacceptedEvidence(path string, now time.Time) CodexSubmissionEvidence {
	return CodexSubmissionEvidence{
		TookInputSince: func(generation string, since time.Time) (bool, error) {
			turnID := strings.TrimPrefix(generation, "thread-unaccepted:")
			return codexRolloutTurnTookInputSince(path, turnID, since)
		},
		TurnEndedBy: func(generation string, at time.Time) (bool, error) {
			turnID := strings.TrimPrefix(generation, "thread-unaccepted:")
			return codexRolloutTurnEndedBy(path, turnID, at)
		},
		UnacceptedAfter: unacceptedQuietWindow,
		Now:             now,
	}
}

func prepareUnacceptedMarker(t *testing.T, phase string) (*CodexSubmissionMarker, string) {
	t.Helper()
	marker, err := PrepareCodexSubmissionMarker(
		"instance-unaccepted", "thread-unaccepted", "thread-unaccepted:turn-prior", unacceptedMarkerAt,
	)
	if err != nil {
		t.Fatal(err)
	}
	switch phase {
	case CodexSubmissionPhaseSubmitted:
		err = marker.MarkSubmitted(unacceptedMarkerAt.Add(400 * time.Millisecond))
	case codexSubmissionPhaseAmbiguous:
		err = marker.MarkTransportAmbiguous(unacceptedMarkerAt.Add(400 * time.Millisecond))
	}
	if err != nil {
		t.Fatal(err)
	}
	path, err := codexSubmissionMarkerPath(marker.CodexSessionID)
	if err != nil {
		t.Fatal(err)
	}
	return marker, path
}

func TestCodexSubmissionMarker_DroppedAfterRelaunchClears(t *testing.T) {
	isolateCodexSubmissionMarkers(t)
	marker, markerPath := prepareUnacceptedMarker(t, CodexSubmissionPhaseSubmitted)
	rollout := observedUnacceptedRollout(t)

	// The pre-fix contract alone still refuses: no newer generation, no
	// mid-turn input.
	if _, err := ReconcileCodexSubmissionMarker(marker.InstanceID, marker.CodexSessionID,
		marker.PriorTurnGeneration, unacceptedEvidence(rollout, unacceptedRetryAt).TookInputSince,
	); err == nil || !strings.Contains(err.Error(), "manually remove") {
		t.Fatalf("legacy reconcile: err=%v, want the manual-removal refusal", err)
	}

	accepted, err := ReconcileCodexSubmissionMarkerWith(marker.InstanceID, marker.CodexSessionID,
		marker.PriorTurnGeneration, unacceptedEvidence(rollout, unacceptedRetryAt))
	if err != nil || accepted != marker.PriorTurnGeneration {
		t.Fatalf("dropped submission did not reconcile: accepted=%q err=%v", accepted, err)
	}
	if _, statErr := os.Stat(markerPath); !os.IsNotExist(statErr) {
		t.Fatalf("dropped submission's marker still exists: %v", statErr)
	}
}

func TestCodexSubmissionMarker_UnacceptedKeepsRefusingWithoutProof(t *testing.T) {
	interrupted := writeUnacceptedRollout(t,
		issue2836TurnStart("turn-prior", unacceptedTurnStart),
		unacceptedTurnEndRecord("turn_aborted", "turn-prior", unacceptedTurnEnd),
	)
	runningAtAttempt := writeUnacceptedRollout(t,
		issue2836TurnStart("turn-prior", unacceptedTurnStart),
		unacceptedTurnEndRecord("task_complete", "turn-prior", unacceptedMarkerAt.Add(time.Minute)),
	)
	stillRunning := writeUnacceptedRollout(t,
		issue2836TurnStart("turn-prior", unacceptedTurnStart),
		issue2836UserItem("turn-prior", unacceptedTurnStart.Add(time.Second)),
	)
	tests := []struct {
		name    string
		phase   string
		rollout func(*testing.T) string
		now     time.Time
		mutate  func(*CodexSubmissionEvidence)
		clears  bool
	}{
		{name: "interrupted prior turn counts as idle", phase: CodexSubmissionPhaseSubmitted,
			rollout: func(*testing.T) string { return interrupted }, now: unacceptedRetryAt, clears: true},
		{name: "inside the quiet window", phase: CodexSubmissionPhaseSubmitted,
			rollout: observedUnacceptedRollout, now: unacceptedMarkerAt.Add(unacceptedQuietWindow - time.Second)},
		{name: "prepared attempt has no submission evidence", phase: CodexSubmissionPhasePrepared,
			rollout: observedUnacceptedRollout, now: unacceptedRetryAt},
		{name: "transport-ambiguous attempt may sit in the composer", phase: codexSubmissionPhaseAmbiguous,
			rollout: observedUnacceptedRollout, now: unacceptedRetryAt},
		{name: "prior turn still running at the attempt", phase: CodexSubmissionPhaseSubmitted,
			rollout: func(*testing.T) string { return runningAtAttempt }, now: unacceptedRetryAt},
		{name: "prior turn still running", phase: CodexSubmissionPhaseSubmitted,
			rollout: func(*testing.T) string { return stillRunning }, now: unacceptedRetryAt},
		{name: "no turn-end evidence source", phase: CodexSubmissionPhaseSubmitted,
			rollout: observedUnacceptedRollout, now: unacceptedRetryAt,
			mutate: func(e *CodexSubmissionEvidence) { e.TurnEndedBy = nil }},
		{name: "quiet window disabled", phase: CodexSubmissionPhaseSubmitted,
			rollout: observedUnacceptedRollout, now: unacceptedRetryAt,
			mutate: func(e *CodexSubmissionEvidence) { e.UnacceptedAfter = 0 }},
		{name: "unreadable rollout", phase: CodexSubmissionPhaseSubmitted,
			rollout: func(t *testing.T) string { return filepath.Join(t.TempDir(), "missing.jsonl") }, now: unacceptedRetryAt},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isolateCodexSubmissionMarkers(t)
			marker, markerPath := prepareUnacceptedMarker(t, tc.phase)
			evidence := unacceptedEvidence(tc.rollout(t), tc.now)
			if tc.mutate != nil {
				tc.mutate(&evidence)
			}
			accepted, err := ReconcileCodexSubmissionMarkerWith(marker.InstanceID, marker.CodexSessionID,
				marker.PriorTurnGeneration, evidence)
			_, statErr := os.Stat(markerPath)
			if tc.clears {
				if err != nil || accepted != marker.PriorTurnGeneration || !os.IsNotExist(statErr) {
					t.Fatalf("accepted=%q err=%v marker stat=%v, want cleared", accepted, err, statErr)
				}
				return
			}
			if err == nil || accepted != "" || !strings.Contains(err.Error(), "manually remove") {
				t.Fatalf("accepted=%q err=%v, want the manual-removal refusal", accepted, err)
			}
			if statErr != nil {
				t.Fatalf("marker was removed: %v", statErr)
			}
		})
	}
}

// A marker for a thread with no turn yet has no idle turn to judge by.
func TestCodexSubmissionMarker_UnacceptedNeedsAPriorTurn(t *testing.T) {
	isolateCodexSubmissionMarkers(t)
	marker, err := PrepareCodexSubmissionMarker("instance-unaccepted", "thread-unaccepted", "", unacceptedMarkerAt)
	if err != nil {
		t.Fatal(err)
	}
	if err := marker.MarkSubmitted(unacceptedMarkerAt); err != nil {
		t.Fatal(err)
	}
	evidence := unacceptedEvidence(observedUnacceptedRollout(t), unacceptedRetryAt)
	evidence.TurnEndedBy = func(string, time.Time) (bool, error) {
		t.Fatal("a thread with no turn has no turn end to read")
		return true, nil
	}
	if accepted, err := ReconcileCodexSubmissionMarkerWith(marker.InstanceID, marker.CodexSessionID, "", evidence); err == nil {
		t.Fatalf("marker without a turn reconciled as %q", accepted)
	}
}

func TestCodexTurnEndedByFromRollout(t *testing.T) {
	tests := []struct {
		name  string
		lines []string
		at    time.Time
		want  bool
	}{
		{name: "completed before", at: unacceptedMarkerAt, want: true, lines: []string{
			issue2836TurnStart("turn-prior", unacceptedTurnStart),
			unacceptedTurnEndRecord("task_complete", "turn-prior", unacceptedTurnEnd),
			unacceptedSettingsRecord(unacceptedRelaunch),
		}},
		{name: "turn_complete encoding", at: unacceptedMarkerAt, want: true, lines: []string{
			issue2836TurnStart("turn-prior", unacceptedTurnStart),
			unacceptedTurnEndRecord("turn_complete", "turn-prior", unacceptedTurnEnd),
		}},
		{name: "completed exactly at", at: unacceptedTurnEnd, want: true, lines: []string{
			issue2836TurnStart("turn-prior", unacceptedTurnStart),
			unacceptedTurnEndRecord("task_complete", "turn-prior", unacceptedTurnEnd),
		}},
		{name: "completed after", at: unacceptedTurnEnd.Add(-time.Millisecond), lines: []string{
			issue2836TurnStart("turn-prior", unacceptedTurnStart),
			unacceptedTurnEndRecord("task_complete", "turn-prior", unacceptedTurnEnd),
		}},
		{name: "no end", at: unacceptedMarkerAt, lines: []string{
			issue2836TurnStart("turn-prior", unacceptedTurnStart),
		}},
		{name: "end of another turn", at: unacceptedMarkerAt, lines: []string{
			issue2836TurnStart("turn-prior", unacceptedTurnStart),
			unacceptedTurnEndRecord("task_complete", "turn-other", unacceptedTurnEnd),
		}},
		{name: "newer turn started", at: unacceptedMarkerAt, lines: []string{
			issue2836TurnStart("turn-prior", unacceptedTurnStart),
			unacceptedTurnEndRecord("task_complete", "turn-prior", unacceptedTurnEnd),
			issue2836TurnStart("turn-next", unacceptedRetryAt),
		}},
		{name: "unreadable end timestamp", at: unacceptedMarkerAt, lines: []string{
			issue2836TurnStart("turn-prior", unacceptedTurnStart),
			`{"timestamp":"later","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-prior"}}`,
		}},
		{name: "a later end with an unreadable timestamp keeps the readable one", at: unacceptedMarkerAt, want: true, lines: []string{
			issue2836TurnStart("turn-prior", unacceptedTurnStart),
			unacceptedTurnEndRecord("task_complete", "turn-prior", unacceptedTurnEnd),
			`{"timestamp":"later","type":"event_msg","payload":{"type":"turn_aborted","turn_id":"turn-prior"}}`,
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := codexRolloutTurnEndedBy(writeUnacceptedRollout(t, tc.lines...), "turn-prior", tc.at)
			if err != nil || got != tc.want {
				t.Fatalf("ended = %v, err = %v; want %v", got, err, tc.want)
			}
		})
	}
}
