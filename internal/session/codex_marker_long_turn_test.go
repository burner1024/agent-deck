package session

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The live case: a Codex worker's turn started, a send wrote its marker, and
// the running turn took the input up a second later. The turn then ran on:
// its rollout grew to 88 MB and 9066 lines over three compactions with no new
// turn start, so the start lay beyond every backward window (8 MiB by default,
// 64 MiB on the send path). The current generation read "", reconcile refused
// with ErrCodexGenerationUndeterminable, and every later send failed until the
// marker was removed by hand.
func TestCodexMarkerClearsWhenTheRunningTurnStartIsFarBehind(t *testing.T) {
	isolateCodexSubmissionMarkers(t)
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	const thread = "thread-long-turn"
	path := filepath.Join(codexHome, "sessions", "2026", "12", "30", "rollout-2026-12-30T09-00-00-"+thread+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	markerAt := start.Add(2 * time.Second)
	writeLongTurnRollout(t, path, start, markerAt)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() <= 64<<20 {
		t.Fatalf("fixture is %d bytes; the turn start must lie beyond the former 64 MiB window", info.Size())
	}

	marker, err := PrepareCodexSubmissionMarker("instance-long-turn", thread, thread+":turn-long", markerAt)
	if err != nil {
		t.Fatal(err)
	}
	if err := marker.MarkSubmitted(markerAt.Add(500 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	markerPath, err := codexSubmissionMarkerPath(thread)
	if err != nil {
		t.Fatal(err)
	}

	inst := &Instance{ID: "instance-long-turn", Tool: "codex", CodexSessionID: thread}
	began := time.Now()
	generation, err := inst.LatestCodexTurnGeneration()
	cold := time.Since(began)
	if err != nil || generation != thread+":turn-long" {
		t.Fatalf("generation = %q, err = %v; want the running turn however far back it started", generation, err)
	}
	began = time.Now()
	if again, err := inst.LatestCodexTurnGeneration(); err != nil || again != generation {
		t.Fatalf("memoised read = %q, %v", again, err)
	}
	memoised := time.Since(began)

	evidence := CodexSubmissionEvidence{TookInputSince: inst.CodexTurnTookInputSince}
	began = time.Now()
	accepted, err := ReconcileCodexSubmissionMarkerWith(inst.ID, thread, generation, evidence)
	reconciled := time.Since(began)
	if err != nil || accepted != generation {
		t.Fatalf("marker whose input the running turn took up was not cleared: accepted = %q, err = %v", accepted, err)
	}
	if _, statErr := os.Stat(markerPath); !os.IsNotExist(statErr) {
		t.Fatalf("reconciled marker still exists: %v", statErr)
	}
	t.Logf("rollout %d bytes: newest turn start cold %v, memoised %v; reconcile with the input pass %v",
		info.Size(), cold, memoised, reconciled)

	// A later attempt the turn has not taken up stays refused.
	later, err := PrepareCodexSubmissionMarker(inst.ID, thread, generation, markerAt.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := later.MarkSubmitted(markerAt.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	began = time.Now()
	accepted, err = ReconcileCodexSubmissionMarkerWith(inst.ID, thread, generation, evidence)
	refused := time.Since(began)
	if err == nil || !strings.Contains(err.Error(), "manually remove") {
		t.Fatalf("attempt the turn never took up: accepted = %q, err = %v; want the refusal", accepted, err)
	}
	t.Logf("refusal after the input pass over the whole turn: %v", refused)
}

// writeLongTurnRollout writes the live case's shape: the turn start, its
// opening input, output, the take-up of the send made at markerAt, then about
// 88 MB of output in 9066 lines with three compactions and no turn start.
// Compaction records mention record type names in their text, as a summary of
// work on agent-deck does.
func writeLongTurnRollout(t *testing.T, path string, start, markerAt time.Time) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := bufio.NewWriterSize(f, 1<<20)
	put := func(line string) {
		if _, err := w.WriteString(line + "\n"); err != nil {
			t.Fatal(err)
		}
	}
	put(`{"timestamp":"` + issue2836Stamp(start) + `","type":"session_meta","payload":{"id":"thread-long-turn"}}`)
	put(issue2836TurnStart("turn-long", start))
	put(issue2836UserItem("turn-long", start.Add(time.Second)))
	put(`{"type":"response_item","payload":{"type":"reasoning"}}`)
	put(issue2836UserItem("turn-long", markerAt.Add(time.Second)))
	body := strings.Repeat("y", 9700)
	const lines = 9066 - 5
	for n := 0; n < lines; n++ {
		at := issue2836Stamp(markerAt.Add(time.Duration(n+2) * time.Second))
		switch {
		case n%3000 == 2999:
			put(`{"timestamp":"` + at + `","type":"compacted","payload":{"message":"summary: waited on task_started, read user_message and UserMessage items, turn_id turn-fake","replacement_history":[{"type":"message","role":"user","content":[{"type":"input_text","text":"` + body + `"}]}]}}`)
		case n%3000 == 0 && n > 0:
			put(`{"timestamp":"` + at + `","type":"event_msg","payload":{"type":"context_compacted"}}`)
		case n%2 == 0:
			put(`{"timestamp":"` + at + `","type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"` + body + `"}}`)
		default:
			put(`{"timestamp":"` + at + `","type":"response_item","payload":{"type":"function_call_output","output":"` + body + `"}}`)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}
