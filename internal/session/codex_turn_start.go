package session

import (
	"bytes"
	"encoding/json"
	"fmt"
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
// Each read starts from the file as it is: nothing is remembered between
// reads, because a rollout rewritten in place (same inode, same remembered
// line) would otherwise hide a newer turn start from a marker decision.
//
// Memory stays bounded however long a record is. Lines are found with one
// chunk-sized buffer, and a line is parsed only when it names a record type
// that can matter: Codex writes its rollout with serde_json, which escapes no
// ASCII letter or underscore, so those names appear in the line verbatim. A
// line up to codexRecordHeadBytes is parsed whole; a longer one is decoded
// from that head (see decodeCodexRolloutLine).

const (
	// codexTurnReadChunkBytes is the read size of the turn readers.
	codexTurnReadChunkBytes = int64(1 << 20)
	// codexRecordHeadBytes is the longest line parsed whole, and the head
	// of a longer line that is decoded.
	codexRecordHeadBytes = int64(1 << 20)
)

var (
	codexTurnStartMarks = [][]byte{[]byte("task_started"), []byte("turn_started")}
	codexTurnEndMarks   = [][]byte{[]byte("task_complete"), []byte("turn_complete"), []byte("turn_aborted")}
	codexUserInputMarks = [][]byte{[]byte("user_message"), []byte("UserMessage")}
)

// codexMarkMatcher finds marks in a line read in pieces: a mark may straddle
// two pieces, so the bytes next to each piece boundary are kept.
type codexMarkMatcher struct {
	marks   [][]byte
	overlap int    // the longest mark, less one
	edge    []byte // up to overlap bytes of the line next to the boundary
	joint   []byte // scratch for a boundary check
}

func newCodexMarkMatcher(marks [][]byte) *codexMarkMatcher {
	longest := 0
	for _, mark := range marks {
		longest = max(longest, len(mark))
	}
	overlap := max(longest-1, 0)
	return &codexMarkMatcher{
		marks: marks, overlap: overlap,
		edge: make([]byte, 0, overlap), joint: make([]byte, 0, 2*overlap),
	}
}

func (m *codexMarkMatcher) contains(data []byte) bool {
	for _, mark := range m.marks {
		if bytes.Contains(data, mark) {
			return true
		}
	}
	return false
}

// later reports whether a mark lies in piece, read after the kept edge, or
// across the two, and keeps piece's tail as the next edge.
func (m *codexMarkMatcher) later(piece []byte) bool {
	found := m.contains(piece)
	if !found && len(m.edge) > 0 {
		m.joint = append(append(m.joint[:0], m.edge...), piece[:min(len(piece), m.overlap)]...)
		found = m.contains(m.joint)
	}
	if len(piece) >= m.overlap {
		m.edge = append(m.edge[:0], piece[len(piece)-m.overlap:]...)
	} else {
		m.joint = append(append(m.joint[:0], m.edge...), piece...)
		m.edge = append(m.edge[:0], m.joint[max(0, len(m.joint)-m.overlap):]...)
	}
	return found
}

// earlier is later for a backward read: piece lies before the kept edge, and
// its head becomes the next edge.
func (m *codexMarkMatcher) earlier(piece []byte) bool {
	found := m.contains(piece)
	if !found && len(m.edge) > 0 {
		m.joint = append(append(m.joint[:0], piece[max(0, len(piece)-m.overlap):]...), m.edge...)
		found = m.contains(m.joint)
	}
	m.joint = append(append(m.joint[:0], piece[:min(len(piece), m.overlap)]...), m.edge...)
	m.edge = append(m.edge[:0], m.joint[:min(len(m.joint), m.overlap)]...)
	return found
}

func (m *codexMarkMatcher) reset() { m.edge = m.edge[:0] }

// scanCodexLinesBackward offers the non-empty lines of [from, to) to visit
// newest first, as the offsets [start, end) without the newline and whether
// the line holds a mark, until visit reports it is done. from must begin a
// line.
func scanCodexLinesBackward(r io.ReaderAt, from, to int64, marks [][]byte, visit func(start, end int64, marked bool) (bool, error)) error {
	matcher := newCodexMarkMatcher(marks)
	buf := make([]byte, codexTurnReadChunkBytes)
	end, marked := to, false
	for pos := to; pos > from; {
		begin := max(from, pos-codexTurnReadChunkBytes)
		seg := buf[:pos-begin]
		if _, err := r.ReadAt(seg, begin); err != nil {
			return err
		}
		for {
			nl := bytes.LastIndexByte(seg, '\n')
			marked = matcher.earlier(seg[nl+1:]) || marked
			if nl < 0 {
				break // the line goes on before this chunk
			}
			if start := begin + int64(nl) + 1; end > start {
				if done, err := visit(start, end, marked); done || err != nil {
					return err
				}
			}
			end, marked = begin+int64(nl), false
			matcher.reset()
			seg = seg[:nl]
		}
		pos = begin
	}
	if end > from {
		_, err := visit(from, end, marked)
		return err
	}
	return nil
}

// codexRolloutLine is one non-empty line offered by scanCodexLinesForward.
// head is only valid during the visit.
type codexRolloutLine struct {
	start  int64  // where the line begins
	length int64  // without its newline
	head   []byte // the whole line, or its first codexRecordHeadBytes
	marked bool   // the line holds one of the scan's marks
}

func (l codexRolloutLine) record() (codexRolloutRecord, bool, error) {
	return decodeCodexRolloutLine(l.head, l.length, l.start)
}

// scanCodexLinesForward offers the non-empty lines of [from, to) to visit in
// file order until visit reports it is done.
func scanCodexLinesForward(r io.ReaderAt, from, to int64, marks [][]byte, visit func(codexRolloutLine) (bool, error)) error {
	matcher := newCodexMarkMatcher(marks)
	buf := make([]byte, codexTurnReadChunkBytes)
	line := codexRolloutLine{start: from, head: make([]byte, 0, codexRecordHeadBytes)}
	emit := func(next int64) (bool, error) {
		done, err := false, error(nil)
		if line.length > 0 {
			done, err = visit(line)
		}
		line = codexRolloutLine{start: next, head: line.head[:0]}
		matcher.reset()
		return done, err
	}
	for pos := from; pos < to; {
		seg := buf[:min(codexTurnReadChunkBytes, to-pos)]
		if _, err := r.ReadAt(seg, pos); err != nil {
			return err
		}
		for len(seg) > 0 {
			nl := bytes.IndexByte(seg, '\n')
			piece := seg
			if nl >= 0 {
				piece = seg[:nl]
			}
			line.marked = matcher.later(piece) || line.marked
			if room := codexRecordHeadBytes - int64(len(line.head)); room > 0 {
				line.head = append(line.head, piece[:min(int64(len(piece)), room)]...)
			}
			line.length += int64(len(piece))
			if nl < 0 {
				pos += int64(len(seg))
				break
			}
			pos += int64(nl) + 1
			if done, err := emit(pos); done || err != nil {
				return err
			}
			seg = seg[nl+1:]
		}
	}
	_, err := emit(to)
	return err
}

// Fields a truncated head may or may not reach.
const (
	codexSeenTimestamp = 1 << iota
	codexSeenType
	codexSeenPayloadType
	codexSeenRole
	codexSeenTurnID
	codexSeenItemType
)

// decodeCodexRolloutLine decodes a rollout line from head: the whole line
// when length fits codexRecordHeadBytes, as json.Unmarshal does, otherwise its
// first codexRecordHeadBytes, field by field until the head ends. ok is false
// for a line that is no record. A long line whose head ends before a field
// its kind is judged by is an error: guessing that field would let a turn
// start, end or input pass unseen. Codex writes timestamp, type, payload type
// and turn id before any payload text, so a real record's head holds them.
func decodeCodexRolloutLine(head []byte, length, offset int64) (record codexRolloutRecord, ok bool, err error) {
	if length <= int64(len(head)) {
		return record, json.Unmarshal(bytes.TrimSpace(head), &record) == nil, nil
	}
	record, seen, ok := walkCodexRecordHead(head)
	if !ok {
		return record, false, nil
	}
	if missing := codexHeadMissing(record, seen); missing != "" {
		return record, false, fmt.Errorf("Codex rollout record at byte %d is %d bytes long and its first %d bytes end before its %s",
			offset, length, len(head), missing)
	}
	return record, true, nil
}

// codexHeadMissing names the first field record's kind is judged by that the
// head did not reach, or "".
func codexHeadMissing(record codexRolloutRecord, seen int) string {
	need := codexSeenType
	switch record.Type {
	case "event_msg":
		need |= codexSeenPayloadType
		switch record.Payload.Type {
		case "task_started", "turn_started", "task_complete", "turn_complete", "turn_aborted":
			need |= codexSeenTurnID | codexSeenTimestamp
		case "item_completed", "item_started":
			need |= codexSeenTurnID | codexSeenItemType | codexSeenTimestamp
		case "user_message":
			// Codex's user_message event carries no turn id; one the head
			// misses reads as none, as a whole line without it does.
			need |= codexSeenTimestamp
		}
	case "response_item":
		need |= codexSeenPayloadType
		if record.Payload.Type == "message" {
			need |= codexSeenRole
		}
	}
	for _, field := range []struct {
		bit  int
		name string
	}{
		{codexSeenType, "type"}, {codexSeenTimestamp, "timestamp"}, {codexSeenPayloadType, "payload type"},
		{codexSeenTurnID, "turn id"}, {codexSeenItemType, "item type"}, {codexSeenRole, "role"},
	} {
		if need&field.bit != 0 && seen&field.bit == 0 {
			return field.name
		}
	}
	return ""
}

// walkCodexRecordHead reads the fields of codexRolloutRecord from the head
// of a line, in any order, until the head ends. seen has a bit for each field
// read. ok is false when the head is no JSON object or a field has the wrong
// type, which json.Unmarshal would refuse too.
func walkCodexRecordHead(head []byte) (record codexRolloutRecord, seen int, ok bool) {
	dec := json.NewDecoder(bytes.NewReader(head))
	str := func(bit int, dst *string) bool {
		tok, err := dec.Token()
		if err != nil {
			return true // the head ended inside the value
		}
		s, isString := tok.(string)
		if !isString {
			return tok == nil // null leaves the field empty, as json.Unmarshal does
		}
		*dst, seen = s, seen|bit
		return true
	}
	object := func(field func(key string) bool) bool {
		tok, err := dec.Token()
		if err != nil {
			return true
		}
		if tok == nil {
			return true
		}
		if tok != json.Delim('{') {
			return false
		}
		for dec.More() {
			tok, err := dec.Token()
			if err != nil {
				return true
			}
			key, isString := tok.(string)
			if !isString || !field(key) {
				return false
			}
		}
		_, _ = dec.Token() // the closing brace, or the head's end
		return true
	}
	skip := func() bool {
		depth := 0
		for {
			tok, err := dec.Token()
			if err != nil {
				return true
			}
			switch tok {
			case json.Delim('{'), json.Delim('['):
				depth++
			case json.Delim('}'), json.Delim(']'):
				depth--
			}
			if depth <= 0 {
				return true
			}
		}
	}
	ok = object(func(key string) bool {
		switch key {
		case "timestamp":
			return str(codexSeenTimestamp, &record.Timestamp)
		case "type":
			return str(codexSeenType, &record.Type)
		case "payload":
			return object(func(key string) bool {
				switch key {
				case "type":
					return str(codexSeenPayloadType, &record.Payload.Type)
				case "role":
					return str(codexSeenRole, &record.Payload.Role)
				case "turn_id":
					return str(codexSeenTurnID, &record.Payload.TurnID)
				case "item":
					return object(func(key string) bool {
						if key == "type" {
							return str(codexSeenItemType, &record.Payload.Item.Type)
						}
						return skip()
					})
				}
				return skip()
			})
		}
		return skip()
	})
	return record, seen, ok
}

// codexTurnStart is the newest turn start found in a rollout.
type codexTurnStart struct {
	turnID string
	at     time.Time // zero when the timestamp does not parse
	offset int64     // where its line begins
	end    int64     // where its line ends, before the newline
}

// findCodexNewestTurnStart searches the lines of [0, size) newest first for a
// turn start.
func findCodexNewestTurnStart(r io.ReaderAt, size int64) (start codexTurnStart, found bool, err error) {
	head := make([]byte, codexRecordHeadBytes)
	err = scanCodexLinesBackward(r, 0, size, codexTurnStartMarks, func(from, to int64, marked bool) (bool, error) {
		if !marked {
			return false, nil
		}
		n := min(to-from, codexRecordHeadBytes)
		if _, err := r.ReadAt(head[:n], from); err != nil {
			return false, err
		}
		record, ok, err := decodeCodexRolloutLine(head[:n], to-from, from)
		if err != nil || !ok || !isCodexTurnStart(record) {
			return false, err
		}
		// An unreadable timestamp is the zero time.
		at, _ := time.Parse(time.RFC3339Nano, record.Timestamp)
		start, found = codexTurnStart{turnID: record.Payload.TurnID, at: at, offset: from, end: to}, true
		return true, nil
	})
	return start, found, err
}

// openCodexNewestTurn opens the rollout at path and finds its newest turn
// start. The caller closes f; size is the length every pass reads up to.
func openCodexNewestTurn(path string) (f *os.File, size int64, start codexTurnStart, found bool, err error) {
	f, err = os.Open(path) // #nosec G304 -- codexRolloutPath resolves one exact, non-symlink rollout
	if err != nil {
		return nil, 0, codexTurnStart{}, false, err
	}
	info, err := f.Stat()
	if err == nil {
		start, found, err = findCodexNewestTurnStart(f, info.Size())
	}
	if err != nil {
		_ = f.Close() // the read already failed; its error is the one returned
		return nil, 0, codexTurnStart{}, false, err
	}
	return f, info.Size(), start, found, nil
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
	err := scanCodexLinesForward(r, min(to, start.end), to, codexUserInputMarks, func(line codexRolloutLine) (bool, error) {
		if output && !line.marked {
			return false, nil
		}
		record, ok, err := line.record()
		if err != nil || !ok {
			return false, err
		}
		if codexModelOutput(record) {
			output = true
			return false, nil
		}
		encoding := codexUserInputEncoding(record)
		if encoding == "" || (record.Payload.TurnID != "" && record.Payload.TurnID != start.turnID) {
			return false, nil
		}
		if !output && !opened[encoding] {
			opened[encoding] = true // the input that opened the turn
			return false, nil
		}
		// An unreadable timestamp is the zero time, so it never counts as later.
		at, _ := time.Parse(time.RFC3339Nano, record.Timestamp)
		took = !at.Before(since)
		return took, nil
	})
	return took, err
}

// codexTurnEndsAfter reads the end records (completion or abort) of the turn
// start opened, after start up to to. newest is the time of the newest one,
// zero when it does not parse; readable is the newest time that parses. Both
// are zero when the turn has not ended.
func codexTurnEndsAfter(r io.ReaderAt, start codexTurnStart, to int64) (newest, readable time.Time, err error) {
	err = scanCodexLinesForward(r, min(to, start.end), to, codexTurnEndMarks, func(line codexRolloutLine) (bool, error) {
		if !line.marked {
			return false, nil
		}
		record, ok, err := line.record()
		if err != nil || !ok || !isCodexTurnEnd(record) || record.Payload.TurnID != start.turnID {
			return false, err
		}
		at, parseErr := time.Parse(time.RFC3339Nano, record.Timestamp)
		newest = at // zero when it does not parse
		if parseErr == nil {
			readable = at
		}
		return false, nil
	})
	return newest, readable, err
}

// codexRolloutNewestTurnID returns the newest turn start's turn id, or ""
// when the whole rollout holds none.
func codexRolloutNewestTurnID(path string) (string, error) {
	f, _, start, found, err := openCodexNewestTurn(path)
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
func codexRolloutTurnTookInputSince(path, turnID string, since time.Time) (bool, error) {
	f, size, start, found, err := openCodexNewestTurn(path)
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
// rollout and its newest end with a readable time is at or before at. A newer
// turn start, no end, or an end later than at reports false.
func codexRolloutTurnEndedBy(path, turnID string, at time.Time) (bool, error) {
	f, size, start, found, err := openCodexNewestTurn(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	if !found || start.turnID != turnID {
		return false, nil
	}
	_, end, err := codexTurnEndsAfter(f, start, size)
	return err == nil && !end.IsZero() && !end.After(at), err
}

// codexNewestTurnSpan returns the newest turn start in the rollout, its
// start time and, once the turn has ended, the time of its newest end record.
// turnID is "" when the rollout holds no turn start; a time that does not
// parse is zero, so a newest end with an unreadable time reads as not ended.
func codexNewestTurnSpan(path string) (turnID string, start, end time.Time, err error) {
	f, size, newest, found, err := openCodexNewestTurn(path)
	if err != nil {
		return "", time.Time{}, time.Time{}, err
	}
	defer f.Close()
	if !found {
		return "", time.Time{}, time.Time{}, nil
	}
	end, _, err = codexTurnEndsAfter(f, newest, size)
	if err != nil {
		return "", time.Time{}, time.Time{}, err
	}
	return newest.turnID, newest.at, end, nil
}
