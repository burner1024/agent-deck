package session

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
)

// The turn consumer's forward transcript reader. It reads a Claude transcript
// once, from the offset the consumer persisted, to the last complete line:
// the offset never moves past a line without its trailing newline (Claude may
// still be writing it), and a line over turnReaderLineCap is skipped once its
// newline is seen. Each record is reduced to the facts the consumer reads.

// turnReaderLineCap bounds one transcript line. A longer one (a huge tool
// result) carries nothing the consumer needs.
const turnReaderLineCap = 8 << 20

// errTurnTranscriptShrank reports a transcript shorter than the persisted
// offset: the consumer's position is gone.
var errTurnTranscriptShrank = errors.New("transcript shorter than the turn reader's offset")

// turnRec is one transcript record as the consumer reads it.
type turnRec struct {
	Off, End  int64
	Type      string
	Subtype   string
	UUID      string
	PromptID  string
	Meta      bool
	Sidechain bool
	Compact   bool
	// APIError marks an assistant record Claude Code wrote for a failed API
	// call (isApiErrorMessage), with its status and error kind.
	APIError       bool
	APIErrorStatus string
	APIErrorKind   string
	// Text is the user prompt's text or the assistant record's text blocks.
	Text       string
	ToolResult bool
	ToolUse    bool
	StopReason string
	TurnOrigin string
	OriginKind string
	// QueuedPrompt is a queued_command attachment's prompt: a message typed
	// into a busy session and absorbed into the running turn.
	QueuedPrompt string
	HookName     string
	// Raw is the line, kept for main's background scan of a turn's region.
	Raw string
}

type turnRawRec struct {
	Type              string          `json:"type"`
	Subtype           string          `json:"subtype"`
	UUID              string          `json:"uuid"`
	PromptID          string          `json:"promptId"`
	IsMeta            bool            `json:"isMeta"`
	IsSidechain       bool            `json:"isSidechain"`
	IsCompactSummary  bool            `json:"isCompactSummary"`
	IsAPIErrorMessage bool            `json:"isApiErrorMessage"`
	APIErrorStatus    json.RawMessage `json:"apiErrorStatus"`
	Error             json.RawMessage `json:"error"`
	TurnOrigin        string          `json:"turnOrigin"`
	Origin            struct {
		Kind string `json:"kind"`
	} `json:"origin"`
	Message struct {
		Role       string          `json:"role"`
		Content    json.RawMessage `json:"content"`
		StopReason *string         `json:"stop_reason"`
	} `json:"message"`
	Attachment struct {
		Type     string `json:"type"`
		Prompt   string `json:"prompt"`
		HookName string `json:"hookName"`
	} `json:"attachment"`
}

// readTurnRecords reads complete records from off and returns them with the
// offset the next read resumes from. A missing transcript is no error: it
// returns nothing and leaves off unchanged.
func readTurnRecords(path string, off int64) ([]turnRec, int64, error) {
	f, err := os.Open(path) // #nosec G304 -- the transcript path comes from the instance or a validated hook payload
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, off, nil
		}
		return nil, off, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, off, err
	}
	if info.Size() < off {
		return nil, off, errTurnTranscriptShrank
	}
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return nil, off, err
	}
	r := bufio.NewReaderSize(f, 256<<10)
	var out []turnRec
	var line []byte
	var lineLen int64 // bytes of the current line read so far, skipped ones included
	skipping := false
	start := off
	for {
		chunk, err := r.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			lineLen += int64(len(chunk))
			if !skipping {
				line = append(line, chunk...)
				if len(line) > turnReaderLineCap {
					skipping, line = true, nil
				}
			}
			continue
		}
		if err != nil {
			// EOF inside a line: leave it for the next read.
			return out, start, nil
		}
		end := start + lineLen + int64(len(chunk))
		if !skipping {
			line = append(line, chunk...)
			if rec, ok := parseTurnRec(line); ok {
				rec.Off, rec.End = start, end
				out = append(out, rec)
			}
		}
		skipping, line, lineLen = false, line[:0], 0
		start = end
	}
}

func parseTurnRec(line []byte) (turnRec, bool) {
	var raw turnRawRec
	if json.Unmarshal(line, &raw) != nil || raw.Type == "" {
		return turnRec{}, false
	}
	rec := turnRec{
		Type: raw.Type, Subtype: raw.Subtype, UUID: raw.UUID, PromptID: raw.PromptID,
		Meta: raw.IsMeta, Sidechain: raw.IsSidechain, Compact: raw.IsCompactSummary,
		APIError: raw.IsAPIErrorMessage, TurnOrigin: raw.TurnOrigin, OriginKind: raw.Origin.Kind,
		HookName: raw.Attachment.HookName,
	}
	if rec.APIError {
		rec.APIErrorStatus = jsonScalar(raw.APIErrorStatus)
		rec.APIErrorKind = jsonScalar(raw.Error)
	}
	switch raw.Type {
	case "user", "assistant":
		rec.Text = strings.TrimSpace(transcriptText(raw.Message.Content))
		rec.ToolResult = raw.Type == "user" && userRecordIsToolResult(raw.Message.Content)
		rec.ToolUse = raw.Type == "assistant" && contentHasBlock(raw.Message.Content, "tool_use")
		if raw.Message.StopReason != nil {
			rec.StopReason = *raw.Message.StopReason
		}
	case "attachment":
		if raw.Attachment.Type == "queued_command" {
			rec.QueuedPrompt = raw.Attachment.Prompt
		}
	}
	if raw.Type != "assistant" {
		// Main's background scan reads launches (user tool results),
		// notifications and turn_duration counts; assistant lines only name
		// tool uses, which the scan needs too, so all lines are kept but
		// each is bounded by the line cap.
		rec.Raw = string(line)
	} else if rec.ToolUse {
		rec.Raw = string(line)
	}
	return rec, true
}

// jsonScalar renders a JSON string or number as text ("" otherwise).
func jsonScalar(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		return n.String()
	}
	return ""
}

// isFeedback reports a "Stop hook feedback:" record: a Stop hook blocked the
// turn's Stop and the turn goes on (probe P2: isMeta, the turn's promptId).
func (r turnRec) isFeedback() bool {
	return r.Type == "user" && strings.HasPrefix(r.Text, "Stop hook feedback:")
}

// isTurnDuration reports the marker Claude Code writes when a turn ends,
// after its Stop hooks ran and did not block it (probe P2).
func (r turnRec) isTurnDuration() bool {
	return r.Type == "system" && r.Subtype == "turn_duration" && !r.Sidechain
}

// promptCandidate reports a main-chain user record that may start a turn:
// not a tool result, a compaction summary, a meta or Skill expansion, a Stop
// hook feedback record, an interrupt marker or local command output. A
// `<command-name>` record is a candidate; whether it starts a turn is only
// known once the next record shows (commandAwaitsNext).
func (r turnRec) promptCandidate() bool {
	if r.Type != "user" || r.Sidechain || r.Meta || r.Compact || r.ToolResult {
		return false
	}
	t := r.Text
	switch {
	case t == "",
		strings.HasPrefix(t, "Stop hook feedback:"),
		strings.HasPrefix(t, "[Request interrupted by user"),
		strings.HasPrefix(t, "<local-command"):
		return false
	}
	return true
}

// isCommand reports a slash-command record.
func (r turnRec) isCommand() bool {
	return strings.HasPrefix(r.Text, "<command-name>") || strings.HasPrefix(r.Text, "<command-message>")
}

// apiErrorText renders an API error record for the parent.
func (r turnRec) apiErrorText() string {
	parts := []string{}
	if r.APIErrorStatus != "" {
		parts = append(parts, r.APIErrorStatus)
	}
	if r.APIErrorKind != "" {
		parts = append(parts, r.APIErrorKind)
	}
	if len(parts) == 0 {
		return strings.TrimSpace(r.Text)
	}
	return strings.Join(parts, "/")
}

// itoa64 renders an offset for keys.
func itoa64(n int64) string { return strconv.FormatInt(n, 10) }
