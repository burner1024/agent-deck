package session

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func scanTestTurnStart(id string) string {
	return `{"type":"event_msg","payload":{"type":"task_started","turn_id":"` + id + `"}}`
}

// codexScanTestRollout places a rollout for thread where the instance looks
// for it and returns its path.
func codexScanTestRollout(t *testing.T, thread string) string {
	t.Helper()
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	path := filepath.Join(codexHome, "sessions", "2026", "12", "30", "rollout-2026-12-30T09-00-00-"+thread+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestFindCodexNewestTurnStartAcrossChunks(t *testing.T) {
	start := scanTestTurnStart
	// A record longer than a read chunk that names a turn start in its text.
	compacted := `{"type":"compacted","payload":{"message":"` + strings.Repeat("z", 3<<20) +
		`{\"type\":\"event_msg\",\"payload\":{\"type\":\"task_started\",\"turn_id\":\"turn-fake\"}}"}}`
	// The backward read's first chunk edge falls inside "task_started" of
	// the newest start: a mark split by a chunk edge is still found.
	edgeLine := start("turn-edge")
	edgeTail := int(codexTurnReadChunkBytes) + strings.Index(edgeLine, "task_started") + 3 - len(edgeLine) - 1
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{name: "start before a line longer than a chunk", want: "turn-real",
			content: start("turn-old") + "\n" + start("turn-real") + "\n" + compacted + "\n" + `{"type":"event_msg","payload":{"type":"agent_message"}}` + "\n"},
		{name: "start across a chunk boundary", want: "turn-real",
			content: strings.Repeat("x", 100) + "\n" + start("turn-real") + "\n" + strings.Repeat("y", int(codexTurnReadChunkBytes)-20) + "\n"},
		{name: "mark split by a chunk edge", want: "turn-edge",
			content: start("turn-old") + "\n" + edgeLine + "\n" + strings.Repeat("x", edgeTail-1) + "\n"},
		{name: "unterminated last line", want: "turn-last",
			content: start("turn-real") + "\n" + start("turn-last")},
		{name: "none", want: "",
			content: compacted + "\n" + `{"type":"response_item","payload":{"type":"task_started","turn_id":"turn-unrelated"}}` + "\n"},
		{name: "empty", want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, found, err := findCodexNewestTurnStart(strings.NewReader(tc.content), int64(len(tc.content)))
			if err != nil || got.turnID != tc.want || found != (tc.want != "") {
				t.Fatalf("got %q (found %v), err %v; want %q", got.turnID, found, err, tc.want)
			}
			if found && tc.content[got.offset:got.end] != start(tc.want) {
				t.Fatalf("span [%d, %d) is not the start line", got.offset, got.end)
			}
		})
	}
}

// The forward read finds an end record whose mark a chunk edge splits.
func TestCodexTurnEndsAfterAcrossAChunkEdge(t *testing.T) {
	startLine := scanTestTurnStart("turn-f")
	ended := time.Date(2026, 12, 30, 9, 30, 0, 0, time.UTC)
	endLine := unacceptedTurnEndRecord("task_complete", "turn-f", ended)
	filler := int(codexTurnReadChunkBytes) - strings.Index(endLine, "task_complete") - 4
	content := startLine + "\n" + strings.Repeat("x", filler-1) + "\n" + endLine + "\n"
	if edge := len(startLine) + int(codexTurnReadChunkBytes); !strings.Contains(content[edge-6:edge+6], "task_co") {
		t.Fatalf("fixture: the chunk edge does not split the mark: %q", content[edge-6:edge+6])
	}
	r := strings.NewReader(content)
	start, found, err := findCodexNewestTurnStart(r, int64(len(content)))
	if err != nil || !found {
		t.Fatalf("start: found %v, err %v", found, err)
	}
	newest, readable, err := codexTurnEndsAfter(r, start, int64(len(content)))
	if err != nil || !newest.Equal(ended) || !readable.Equal(ended) {
		t.Fatalf("ends = %v, %v, err %v; want %v", newest, readable, err, ended)
	}
}

// A rollout rewritten in place (same inode, the earlier newest start at the
// same offset) with a newer start before the earlier read's end: the next read
// finds the newer start. A read that resumed from where the earlier one ended
// kept the stale start, and a marker fenced on the newer turn could then be
// cleared as if a turn after it had been accepted.
func TestCodexTurnGenerationAfterAnInPlaceRewrite(t *testing.T) {
	const thread = "thread-rewrite"
	path := codexScanTestRollout(t, thread)
	filler := strings.Repeat(`{"type":"event_msg","payload":{"type":"agent_message","message":"`+strings.Repeat("x", 1000)+`"}}`+"\n", 2048)
	if err := os.WriteFile(path, []byte(scanTestTurnStart("turn-a")+"\n"+filler), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	inst := &Instance{ID: "instance-rewrite", Tool: "codex", CodexSessionID: thread}
	if got, err := inst.LatestCodexTurnGeneration(); err != nil || got != thread+":turn-a" {
		t.Fatalf("first read = %q, %v", got, err)
	}
	if err := os.WriteFile(path, []byte(scanTestTurnStart("turn-a")+"\n"+scanTestTurnStart("turn-b")+"\n"+filler+filler), 0o600); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || after.Size() <= before.Size() {
		t.Fatalf("fixture: want the same file, grown; same %v, %d -> %d bytes", os.SameFile(before, after), before.Size(), after.Size())
	}
	if got, err := inst.LatestCodexTurnGeneration(); err != nil || got != thread+":turn-b" {
		t.Fatalf("after the rewrite = %q, %v; want turn-b", got, err)
	}
}

// The span keeps the newest end record's own time: an unreadable one reads as
// not ended, so a successor thread is not adopted on it.
func TestCodexNewestTurnSpanNewestEndUnreadable(t *testing.T) {
	path := writeUnacceptedRollout(t,
		issue2836TurnStart("turn-prior", unacceptedTurnStart),
		unacceptedTurnEndRecord("task_complete", "turn-prior", unacceptedTurnEnd),
		`{"timestamp":"later","type":"event_msg","payload":{"type":"turn_aborted","turn_id":"turn-prior"}}`,
	)
	turnID, start, end, err := codexNewestTurnSpan(path)
	if err != nil || turnID != "turn-prior" || !start.Equal(unacceptedTurnStart) || !end.IsZero() {
		t.Fatalf("span = %q %v %v, err %v; want turn-prior from %v, end zero", turnID, start, end, err, unacceptedTurnStart)
	}
}

// writeCodexScanLine writes prefix, n filler bytes and suffix as one line
// without holding the line in memory.
func writeCodexScanLine(t *testing.T, w *bufio.Writer, prefix string, n int, filler byte, suffix string) {
	t.Helper()
	piece := strings.Repeat(string(filler), 1<<20)
	if _, err := w.WriteString(prefix); err != nil {
		t.Fatal(err)
	}
	for ; n > 0; n -= len(piece) {
		if _, err := w.WriteString(piece[:min(n, len(piece))]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.WriteString(suffix + "\n"); err != nil {
		t.Fatal(err)
	}
}

// The turn readers hold no whole record: a rollout with two 48 MiB records
// that name turn starts, inputs and ends in their text (a compaction and a
// pasted prompt that the running turn took up) is read within a bound far
// below one record's size.
func TestCodexTurnReadersBoundMemoryOnOversizedRecords(t *testing.T) {
	const thread = "thread-oversized"
	const huge = 48 << 20
	path := codexScanTestRollout(t, thread)
	start := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	markerAt := start.Add(time.Minute)
	ended := start.Add(time.Hour)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := bufio.NewWriterSize(f, 1<<20)
	for _, line := range []string{
		issue2836TurnStart("turn-big", start),
		issue2836UserItem("turn-big", start.Add(time.Second)),
		`{"timestamp":"` + issue2836Stamp(start.Add(2*time.Second)) + `","type":"response_item","payload":{"type":"reasoning"}}`,
	} {
		if _, err := w.WriteString(line + "\n"); err != nil {
			t.Fatal(err)
		}
	}
	writeCodexScanLine(t, w, `{"timestamp":"`+issue2836Stamp(start.Add(3*time.Second))+`","type":"compacted","payload":{"message":"task_started user_message UserMessage task_complete `, huge, 'z', `"}}`)
	writeCodexScanLine(t, w, `{"timestamp":"`+issue2836Stamp(markerAt.Add(time.Second))+`","type":"event_msg","payload":{"type":"user_message","message":"`, huge, 'u', `"}}`)
	if _, err := w.WriteString(unacceptedTurnEndRecord("task_complete", "turn-big", ended) + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	inst := &Instance{ID: "instance-oversized", Tool: "codex", CodexSessionID: thread}
	generation := thread + ":turn-big"
	const bound = 32 << 20
	measure := func(name string, read func() (bool, error)) {
		t.Helper()
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		ok, err := read()
		runtime.ReadMemStats(&after)
		if err != nil || !ok {
			t.Fatalf("%s: %v, err %v", name, ok, err)
		}
		if allocated := after.TotalAlloc - before.TotalAlloc; allocated > bound {
			t.Fatalf("%s allocated %d bytes for %d-byte records; want at most %d", name, allocated, huge, bound)
		}
	}
	measure("newest turn start", func() (bool, error) {
		got, err := inst.LatestCodexTurnGeneration()
		return got == generation, err
	})
	measure("input since the marker", func() (bool, error) { return inst.CodexTurnTookInputSince(generation, markerAt) })
	measure("turn end", func() (bool, error) { return inst.CodexTurnEndedBy(generation, ended) })
}

// A record longer than one parsed whole is read to its end: a turn id after a
// large field still names the turn.
func TestCodexOversizedTurnStartWithItsTurnIDAfterALargeField(t *testing.T) {
	const thread = "thread-late-turn-id"
	path := codexScanTestRollout(t, thread)
	content := scanTestTurnStart("turn-old") + "\n" +
		`{"timestamp":"2026-12-30T09:00:00.000Z","type":"event_msg","payload":{"type":"task_started","blob":"` +
		strings.Repeat("b", int(codexRecordHeadBytes)+1) + `","turn_id":"turn-late"}}` + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	inst := &Instance{ID: "instance-late-turn-id", Tool: "codex", CodexSessionID: thread}
	if got, err := inst.LatestCodexTurnGeneration(); err != nil || got != thread+":turn-late" {
		t.Fatalf("generation = %q, err = %v; want turn-late", got, err)
	}
}

// A marker stays while the input that would clear it is still being
// appended (or its writer died): an incomplete record over 1 MiB is no
// evidence. Once the record is complete, the marker clears.
func TestCodexMarkerStaysWhileTheTakenInputIsIncomplete(t *testing.T) {
	isolateCodexSubmissionMarkers(t)
	const thread = "thread-incomplete-input"
	path := codexScanTestRollout(t, thread)
	start := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	markerAt := start.Add(time.Minute)
	head := strings.Join([]string{
		issue2836TurnStart("turn-inc", start),
		issue2836UserItem("", start.Add(time.Second)),
		`{"timestamp":"` + issue2836Stamp(start.Add(2*time.Second)) + `","type":"response_item","payload":{"type":"reasoning"}}`,
	}, "\n") + "\n"
	partial := `{"timestamp":"` + issue2836Stamp(markerAt.Add(time.Second)) +
		`","type":"event_msg","payload":{"type":"user_message","message":"` + strings.Repeat("p", 2<<20)
	if err := os.WriteFile(path, []byte(head+partial), 0o600); err != nil {
		t.Fatal(err)
	}
	inst := &Instance{ID: "instance-incomplete-input", Tool: "codex", CodexSessionID: thread}
	generation := thread + ":turn-inc"
	if got, err := inst.LatestCodexTurnGeneration(); err != nil || got != generation {
		t.Fatalf("generation = %q, %v", got, err)
	}
	marker, err := PrepareCodexSubmissionMarker(inst.ID, thread, generation, markerAt)
	if err != nil {
		t.Fatal(err)
	}
	if err := marker.MarkSubmitted(markerAt); err != nil {
		t.Fatal(err)
	}
	markerPath, err := codexSubmissionMarkerPath(thread)
	if err != nil {
		t.Fatal(err)
	}
	evidence := CodexSubmissionEvidence{TookInputSince: inst.CodexTurnTookInputSince}

	accepted, err := ReconcileCodexSubmissionMarkerWith(inst.ID, thread, generation, evidence)
	if err == nil || !strings.Contains(err.Error(), "manually remove") {
		t.Fatalf("incomplete input: accepted = %q, err = %v; want the refusal", accepted, err)
	}
	if _, err := os.Stat(markerPath); err != nil {
		t.Fatalf("incomplete input: marker gone: %v", err)
	}

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`"}}` + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if accepted, err := ReconcileCodexSubmissionMarkerWith(inst.ID, thread, generation, evidence); err != nil || accepted != generation {
		t.Fatalf("completed input: accepted = %q, err = %v; want %q", accepted, err, generation)
	}
	if _, err := os.Stat(markerPath); !os.IsNotExist(err) {
		t.Fatalf("completed input: marker still there: %v", err)
	}
}

// codexScanFields is what the turn readers read of a record.
func codexScanFields(r codexRolloutRecord) [6]string {
	return [6]string{r.Timestamp, r.Type, r.Payload.Type, r.Payload.Role, r.Payload.TurnID, r.Payload.Item.Type}
}

// The streaming scanner reads a line as json.Unmarshal does, with the
// line's outer ASCII white space trimmed; it only adds the bound on a kept
// field's length.
func FuzzCodexRecordScanner(f *testing.F) {
	for _, seed := range []string{
		`{"timestamp":"2026-12-30T09:00:00.000Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t1"}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"text":"a\"b\\c\u00e9"}]},"turn_id":"t"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[1,-0.5e+3,true,false,null,{}]}}`,
		`{"TYPE":"event_msg","Payload":{"Turn_ID":"t","type":"task_complete","last_agent_message":null}}`,
		`{"t\u0079pe":"event_msg","payload":{"type":"turn_\u0073tarted","turn_id":"\u0074"}}`,
		`{"type":"a","type":"b","payload":{"type":"x"},"payload":{"role":"r"},"payload":null}`,
		`{"type":null,"payload":{"item":null,"turn_id":null}}`,
		" \v{\"type\":\"x\"}\f ",
		`null`, ``, `[]`, `"s"`, `1`, `true`, `{}`, `{"a":[]}`, `{"a":[1,]}`, `{"a":1,}`, `{,}`, `{"a"}`,
		`{"type":5}`, `{"type":{}}`, `{"payload":"x"}`, `{"payload":[]}`, `{"payload":{"item":1}}`,
		`{"payload":{"last_agent_message":1}}`, `{"payload":{"item":{"type":[]}}}`, `{"x":{"type":5}}`,
		`{"a":01}`, `{"a":1.}`, `{"a":1e}`, `{"a":-}`, `{"a":.5}`, `{"a":1.5E-7}`, `{"a":-0}`,
		`{"a":"\x"}`, `{"a":"\u12g4"}`, "{\"a\":\"\x01\"}", "{\"a\":\"\xff\"}", `{"type":"\ud800"}`,
		`{"type":"x"} {}`, `{"type":"x"`, `{"type":"x`, `{"a":nul}`, `{"a":nulll}`, `{"a":truex}`,
		strings.Repeat("[", 10001) + strings.Repeat("]", 10001),
		`{"a":` + strings.Repeat("[", 9999) + strings.Repeat("]", 9999) + `}`,
		`{"a":` + strings.Repeat("[", 10000) + strings.Repeat("]", 10000) + `}`,
		`{"type":"` + strings.Repeat("x", codexFieldValueMaxBytes) + `"}`,
		`{"turn_id":"top level, not the payload's"}`,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, line string) {
		var want codexRolloutRecord
		wantOK := json.Unmarshal(bytes.Trim([]byte(line), " \t\n\v\f\r"), &want) == nil
		got, ok, err := scanCodexRecord(strings.NewReader(line), 0, int64(len(line)))
		if err != nil {
			// Only a record json.Unmarshal accepts can have a kept field
			// over the bound.
			if !wantOK {
				t.Fatalf("scanner error %v for %q, which json.Unmarshal refuses", err, line)
			}
			return
		}
		if ok != wantOK || (ok && codexScanFields(got) != codexScanFields(want)) {
			t.Fatalf("scanner %v %q, json.Unmarshal %v %q, for %q", ok, codexScanFields(got), wantOK, codexScanFields(want), line)
		}
	})
}

// A turn whose start is far behind is read as ended once its end is appended.
func TestCodexTurnEndedByFarFromItsStart(t *testing.T) {
	const thread = "thread-long-end"
	path := codexScanTestRollout(t, thread)
	start := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	markerAt := start.Add(2 * time.Second)
	writeLongTurnRollout(t, path, start, markerAt)
	inst := &Instance{ID: "instance-long-end", Tool: "codex", CodexSessionID: thread}
	generation := thread + ":turn-long"
	if ended, err := inst.CodexTurnEndedBy(generation, markerAt.Add(2*time.Hour)); err != nil || ended {
		t.Fatalf("running turn read as ended: %v, %v", ended, err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"timestamp":"` + issue2836Stamp(markerAt.Add(90*time.Minute)) +
		`","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-long"}}` + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if ended, err := inst.CodexTurnEndedBy(generation, markerAt.Add(2*time.Hour)); err != nil || !ended {
		t.Fatalf("completed turn not read as ended: %v, %v", ended, err)
	}
}
