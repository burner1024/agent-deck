package session

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// countingReaderAt counts the bytes a search reads.
type countingReaderAt struct {
	r    io.ReaderAt
	read int64
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.r.ReadAt(p, off)
	c.read += int64(n)
	return n, err
}

func TestFindCodexNewestTurnStartAcrossChunks(t *testing.T) {
	start := func(id string) string {
		return `{"type":"event_msg","payload":{"type":"task_started","turn_id":"` + id + `"}}`
	}
	// A record longer than a read chunk that names a turn start in its text.
	compacted := `{"type":"compacted","payload":{"message":"` + strings.Repeat("z", 3<<20) +
		`{\"type\":\"event_msg\",\"payload\":{\"type\":\"task_started\",\"turn_id\":\"turn-fake\"}}"}}`
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{name: "start before a line longer than a chunk", want: "turn-real",
			content: start("turn-old") + "\n" + start("turn-real") + "\n" + compacted + "\n" + `{"type":"event_msg","payload":{"type":"agent_message"}}` + "\n"},
		{name: "start across a chunk boundary", want: "turn-real",
			content: strings.Repeat("x", 100) + "\n" + start("turn-real") + "\n" + strings.Repeat("y", int(codexTurnReadChunkBytes)-20) + "\n"},
		{name: "unterminated last line", want: "turn-last",
			content: start("turn-real") + "\n" + start("turn-last")},
		{name: "none", want: "",
			content: compacted + "\n" + `{"type":"response_item","payload":{"type":"task_started","turn_id":"turn-unrelated"}}` + "\n"},
		{name: "empty", want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, found, _, err := findCodexNewestTurnStart(strings.NewReader(tc.content), 0, int64(len(tc.content)))
			if err != nil || got.turnID != tc.want || found != (tc.want != "") {
				t.Fatalf("got %q (found %v), err %v; want %q", got.turnID, found, err, tc.want)
			}
			if found && !strings.HasPrefix(tc.content[got.offset:], start(tc.want)) {
				t.Fatalf("offset %d does not begin the start line", got.offset)
			}
		})
	}
}

func TestCodexTurnStartMemoReadsOnlyWhatWasAppended(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	start := func(id string) string {
		return `{"type":"event_msg","payload":{"type":"task_started","turn_id":"` + id + `"}}`
	}
	filler := strings.Repeat(`{"type":"event_msg","payload":{"type":"agent_message","message":"`+strings.Repeat("x", 1000)+`"}}`+"\n", 4096)
	appendTo := func(s string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(s); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	memo := &codexTurnStartMemo{}
	search := func() (string, int64) {
		t.Helper()
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			t.Fatal(err)
		}
		counter := &countingReaderAt{r: f}
		got, found, err := newestCodexTurnStart(counter, path, info, memo)
		if err != nil || !found {
			t.Fatalf("search: found %v, err %v", found, err)
		}
		return got.turnID, counter.read
	}

	appendTo(start("turn-a") + "\n" + filler)
	if id, read := search(); id != "turn-a" || read < int64(len(filler)) {
		t.Fatalf("first search: %q after %d bytes", id, read)
	}
	appendTo(filler)
	if id, read := search(); id != "turn-a" || read > int64(len(filler))+codexTurnReadChunkBytes {
		t.Fatalf("after an append: %q after %d bytes; want turn-a reading about %d", id, read, len(filler))
	}
	if id, read := search(); id != "turn-a" || read > int64(len(start("turn-a")))+1 {
		t.Fatalf("unchanged file: %q after %d bytes; want only the remembered line checked", id, read)
	}
	appendTo(start("turn-b"))
	if id, _ := search(); id != "turn-b" {
		t.Fatalf("unterminated newer start: %q", id)
	}
	appendTo("\n" + filler)
	if id, _ := search(); id != "turn-b" {
		t.Fatalf("terminated newer start: %q", id)
	}
	// Rewritten in place: the remembered line is gone, so the whole file is searched.
	if err := os.WriteFile(path, []byte(filler+start("turn-c")+"\n"+filler+filler+filler), 0o600); err != nil {
		t.Fatal(err)
	}
	if id, _ := search(); id != "turn-c" {
		t.Fatalf("rewritten rollout: %q", id)
	}
	if memo.start.turnID != "turn-c" || !bytes.Equal(memo.start.line, []byte(start("turn-c"))) {
		t.Fatalf("memo remembers %q, want turn-c", memo.start.turnID)
	}
}

// A turn whose start is far behind is read as ended once its end is
// appended, after the instance memoised the start.
func TestCodexTurnEndedByFarFromItsStart(t *testing.T) {
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	const thread = "thread-long-end"
	path := filepath.Join(codexHome, "sessions", "2026", "12", "30", "rollout-2026-12-30T09-00-00-"+thread+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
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
