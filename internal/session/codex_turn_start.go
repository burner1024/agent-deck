package session

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"time"
)

// The turn readers below answer "which turn is newest, and what did it do"
// for the whole rollout, never for a byte window of its tail. A window read
// "" for a turn whose start lay beyond it: a long turn pushes its own start
// many MiB back (one lay past 64 MiB back in an 88 MB rollout after three
// compactions), and the submission marker then refused every later send.
//
// They stay cheap on a large rollout by parsing only lines that can matter.
// Codex writes its rollout with serde_json, which escapes no ASCII letter or
// underscore, so a record's type names appear in its line verbatim: a line
// without them is skipped after a substring search. What is left costs one
// backward pass from EOF to the newest turn start (memoised per instance, so a
// repeat costs only the bytes appended since) and, for the input and end
// questions, one forward pass from that start to EOF.

// codexTurnReadChunkBytes is the read size of the turn readers. A line longer
// than one chunk (a compaction record carries the whole replacement history)
// widens the read to its own length, so no byte is copied more than twice.
const codexTurnReadChunkBytes = int64(1 << 20)

var (
	codexTurnStartMarks = [][]byte{[]byte("task_started"), []byte("turn_started")}
	codexTurnEndMarks   = [][]byte{[]byte("task_complete"), []byte("turn_complete"), []byte("turn_aborted")}
	codexUserInputMarks = [][]byte{[]byte("user_message"), []byte("UserMessage")}
)

func lineHasAny(line []byte, marks [][]byte) bool {
	for _, mark := range marks {
		if bytes.Contains(line, mark) {
			return true
		}
	}
	return false
}

// codexTurnStart is the newest turn start found in a rollout.
type codexTurnStart struct {
	turnID string
	at     time.Time // zero when the timestamp does not parse
	offset int64     // where its line begins
	line   []byte    // the line as read, without its newline
}

// codexTurnStartMemo is the last newest-turn-start search of one rollout.
// A rollout only grows, so the next search of the same file reads only the
// bytes appended after scannedTo and keeps start when they hold no newer one.
type codexTurnStartMemo struct {
	path      string
	file      os.FileInfo
	scannedTo int64 // the whole lines of [0, scannedTo) were searched
	start     codexTurnStart
}

// reusable reports whether the memo still describes the file: the same path
// and inode, not shorter than what was searched, and the remembered start
// line still in place.
func (m *codexTurnStartMemo) reusable(r io.ReaderAt, path string, info os.FileInfo) bool {
	if m == nil || m.file == nil || m.path != path || !os.SameFile(m.file, info) || info.Size() < m.scannedTo {
		return false
	}
	got := make([]byte, len(m.start.line)+1)
	if _, err := r.ReadAt(got, m.start.offset); err != nil {
		return false
	}
	return got[len(got)-1] == '\n' && bytes.Equal(got[:len(got)-1], m.start.line)
}

func parseCodexTurnStartLine(line []byte) (codexTurnStart, bool) {
	if !lineHasAny(line, codexTurnStartMarks) {
		return codexTurnStart{}, false
	}
	var record codexRolloutRecord
	if json.Unmarshal(bytes.TrimSpace(line), &record) != nil || !isCodexTurnStart(record) {
		return codexTurnStart{}, false
	}
	at, _ := time.Parse(time.RFC3339Nano, record.Timestamp)
	return codexTurnStart{turnID: record.Payload.TurnID, at: at, line: bytes.Clone(line)}, true
}

// findCodexNewestTurnStart searches the lines of [from, to) newest first for
// a turn start; from must begin a line. lineEnd is the offset just after the
// last newline in the range (from when it has none).
func findCodexNewestTurnStart(r io.ReaderAt, from, to int64) (start codexTurnStart, found bool, lineEnd int64, err error) {
	lineEnd = -1
	var carry []byte // the head of a line whose start is before the chunk being read
	for end := to; end > from; {
		begin := max(from, end-max(codexTurnReadChunkBytes, int64(len(carry))))
		buf := make([]byte, int(end-begin), int(end-begin)+len(carry))
		if _, err := r.ReadAt(buf, begin); err != nil {
			return codexTurnStart{}, false, 0, err
		}
		buf = append(buf, carry...)
		if lineEnd < 0 {
			if nl := bytes.LastIndexByte(buf, '\n'); nl >= 0 {
				lineEnd = begin + int64(nl) + 1
			}
		}
		stop := len(buf)
		for {
			nl := bytes.LastIndexByte(buf[:stop], '\n')
			if nl < 0 && begin > from {
				break // the line goes on before this chunk
			}
			if start, ok := parseCodexTurnStartLine(buf[nl+1 : stop]); ok {
				start.offset = begin + int64(nl+1)
				return start, true, max(lineEnd, from), nil
			}
			if nl < 0 {
				break
			}
			stop = nl
		}
		carry = buf[:stop]
		end = begin
	}
	return codexTurnStart{}, false, max(lineEnd, from), nil
}

// newestCodexTurnStart finds the newest turn start in the open rollout f.
// memo, when not nil, is an earlier search; it is used while it still
// describes f and is replaced by this search.
func newestCodexTurnStart(f io.ReaderAt, path string, info os.FileInfo, memo *codexTurnStartMemo) (codexTurnStart, bool, error) {
	from := int64(0)
	reuse := memo.reusable(f, path, info)
	if reuse {
		from = memo.scannedTo
	}
	start, found, lineEnd, err := findCodexNewestTurnStart(f, from, info.Size())
	if err != nil {
		return codexTurnStart{}, false, err
	}
	switch {
	case found && start.offset+int64(len(start.line)) < lineEnd:
		if memo != nil {
			*memo = codexTurnStartMemo{path: path, file: info, scannedTo: lineEnd, start: start}
		}
	case found:
		// The start is the last line and has no newline yet: the next
		// search reads it again, from the memo as it stands.
	case reuse:
		start, found = memo.start, true
		memo.scannedTo = lineEnd
	}
	return start, found, nil
}

// openCodexNewestTurn opens the rollout at path and finds its newest turn
// start. The caller closes f; size is the length both passes read up to.
func openCodexNewestTurn(path string, memo *codexTurnStartMemo) (f *os.File, size int64, start codexTurnStart, found bool, err error) {
	f, err = os.Open(path) // #nosec G304 -- codexRolloutPath resolves one exact, non-symlink rollout
	if err != nil {
		return nil, 0, codexTurnStart{}, false, err
	}
	info, err := f.Stat()
	if err == nil {
		start, found, err = newestCodexTurnStart(f, path, info, memo)
	}
	if err != nil {
		_ = f.Close()
		return nil, 0, codexTurnStart{}, false, err
	}
	return f, info.Size(), start, found, nil
}

// forEachCodexRolloutLine offers the lines of [from, to) to visit in file
// order until it reports it is done. A line is only valid during its call.
func forEachCodexRolloutLine(r io.ReaderAt, from, to int64, visit func(line []byte) bool) error {
	buf := make([]byte, codexTurnReadChunkBytes)
	var pending []byte
	for off := from; off < to; {
		n := int(min(int64(len(buf)), to-off))
		if _, err := r.ReadAt(buf[:n], off); err != nil {
			return err
		}
		off += int64(n)
		chunk := buf[:n]
		for {
			nl := bytes.IndexByte(chunk, '\n')
			if nl < 0 {
				pending = append(pending, chunk...)
				break
			}
			line := chunk[:nl]
			if len(pending) > 0 {
				pending = append(pending, line...)
				line = pending
			}
			if visit(line) {
				return nil
			}
			pending = pending[:0]
			chunk = chunk[nl+1:]
		}
	}
	if len(pending) > 0 {
		visit(pending)
	}
	return nil
}

// codexTurnTookInputAfter reports whether the turn start opened took up user
// input recorded at or after since, beyond its opening input: the earliest
// input of each encoding before the model's first output (issue #2836). It
// reads the lines after start up to to; start must be the newest turn start.
// Only record types, turn ids and timestamps are read. Once the model has
// output, only lines that can carry user input are parsed.
func codexTurnTookInputAfter(r io.ReaderAt, start codexTurnStart, to int64, since time.Time) (bool, error) {
	output, took := false, false
	opened := map[string]bool{}
	err := forEachCodexRolloutLine(r, min(to, start.offset+int64(len(start.line))), to, func(line []byte) bool {
		if output && !lineHasAny(line, codexUserInputMarks) {
			return false
		}
		var record codexRolloutRecord
		if json.Unmarshal(bytes.TrimSpace(line), &record) != nil {
			return false
		}
		if codexModelOutput(record) {
			output = true
			return false
		}
		encoding := codexUserInputEncoding(record)
		if encoding == "" || (record.Payload.TurnID != "" && record.Payload.TurnID != start.turnID) {
			return false
		}
		if !output && !opened[encoding] {
			opened[encoding] = true // the input that opened the turn
			return false
		}
		// An unreadable timestamp is the zero time, so it never counts as later.
		at, _ := time.Parse(time.RFC3339Nano, record.Timestamp)
		took = !at.Before(since)
		return took
	})
	return took, err
}

// codexTurnEndAfter returns when the turn start opened ended: the time of its
// newest end record (completion or abort) after start up to to, zero when it
// has none yet or that time does not parse.
func codexTurnEndAfter(r io.ReaderAt, start codexTurnStart, to int64) (time.Time, error) {
	var end time.Time
	err := forEachCodexRolloutLine(r, min(to, start.offset+int64(len(start.line))), to, func(line []byte) bool {
		if !lineHasAny(line, codexTurnEndMarks) {
			return false
		}
		var record codexRolloutRecord
		if json.Unmarshal(bytes.TrimSpace(line), &record) == nil && isCodexTurnEnd(record) &&
			record.Payload.TurnID == start.turnID {
			end, _ = time.Parse(time.RFC3339Nano, record.Timestamp)
		}
		return false
	})
	return end, err
}

// codexRolloutNewestTurnID returns the newest turn start's turn id, or ""
// when the whole rollout holds none.
func codexRolloutNewestTurnID(path string, memo *codexTurnStartMemo) (string, error) {
	f, _, start, found, err := openCodexNewestTurn(path, memo)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if !found {
		return "", nil
	}
	return start.turnID, nil
}

// codexRolloutTurnTookInputSince reports whether turnID is the newest turn in
// the rollout and took up user input recorded at or after since, beyond the
// input that opened it (issue #2836). Codex starts no turn for input sent
// while a turn runs; the running turn records it as one more user input. A
// newer turn, or no turn, reports false.
func codexRolloutTurnTookInputSince(path string, memo *codexTurnStartMemo, turnID string, since time.Time) (bool, error) {
	f, size, start, found, err := openCodexNewestTurn(path, memo)
	if err != nil {
		return false, err
	}
	defer f.Close()
	if !found || start.turnID != turnID {
		return false, nil
	}
	return codexTurnTookInputAfter(f, start, size, since)
}

// codexRolloutTurnEndedBy reports whether turnID is the newest turn in the
// rollout and its end is recorded at or before at. A newer turn start, a
// missing or later end, or an unreadable end timestamp all report false.
func codexRolloutTurnEndedBy(path string, memo *codexTurnStartMemo, turnID string, at time.Time) (bool, error) {
	f, size, start, found, err := openCodexNewestTurn(path, memo)
	if err != nil {
		return false, err
	}
	defer f.Close()
	if !found || start.turnID != turnID {
		return false, nil
	}
	end, err := codexTurnEndAfter(f, start, size)
	return err == nil && !end.IsZero() && !end.After(at), err
}

// codexNewestTurnSpan returns the newest turn start in the rollout, its
// start time and, once the turn has ended, its end time. turnID is "" when
// the rollout holds no turn start; a time that does not parse is zero.
func codexNewestTurnSpan(path string, memo *codexTurnStartMemo) (turnID string, start, end time.Time, err error) {
	f, size, newest, found, err := openCodexNewestTurn(path, memo)
	if err != nil {
		return "", time.Time{}, time.Time{}, err
	}
	defer f.Close()
	if !found {
		return "", time.Time{}, time.Time{}, nil
	}
	end, err = codexTurnEndAfter(f, newest, size)
	if err != nil {
		return "", time.Time{}, time.Time{}, err
	}
	return newest.turnID, newest.at, end, nil
}

// codexTurnMemo returns a copy of the instance's turn-start memo for one
// read; keepCodexTurnMemo stores it back after a read that succeeded.
func (i *Instance) codexTurnMemo() *codexTurnStartMemo {
	i.mu.RLock()
	memo := i.codexTurnStart
	i.mu.RUnlock()
	return &memo
}

func (i *Instance) keepCodexTurnMemo(memo *codexTurnStartMemo) {
	i.mu.Lock()
	i.codexTurnStart = *memo
	i.mu.Unlock()
}
