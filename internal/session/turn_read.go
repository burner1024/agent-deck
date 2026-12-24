package session

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/asheshgoplani/agent-deck/internal/comms"
)

// ErrTurnNotFound reports a turn uuid that names no assistant record in the
// session's transcript.
var ErrTurnNotFound = errors.New("turn not found")

// GetTurnResponse returns the text of one past turn of a Claude session: the
// assistant record whose transcript uuid is turnUUID, the identity an inbox
// record carries as turn_uuid. Unlike GetLastResponse it still answers after
// the session has taken newer turns, so a record cut to the size cap can name
// a read of its own text. The text is the one the record's turn facts took
// (classifyTranscriptTail): the record's text blocks, blank-trimmed.
func (i *Instance) GetTurnResponse(peers []*Instance, turnUUID string) (*ResponseOutput, error) {
	turnUUID = strings.TrimSpace(turnUUID)
	if turnUUID == "" {
		return nil, errors.New("empty turn uuid")
	}
	if !IsClaudeCompatible(i.Tool) {
		return nil, fmt.Errorf("reading a turn by uuid needs a Claude transcript; session %s runs %s", i.ID, i.Tool)
	}
	path, err := i.GetJSONLPathChecked(peers)
	if err != nil {
		return nil, err
	}
	if path == "" {
		return nil, fmt.Errorf("session %s has no transcript on this host", i.ID)
	}
	return readTranscriptTurn(path, turnUUID, i.ClaudeSessionID)
}

// readTranscriptTurn scans the transcript at path for the main-chain
// assistant record turnUUID names.
func readTranscriptTurn(path, turnUUID, sessionID string) (*ResponseOutput, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("opening transcript: %w", err)
	}
	defer f.Close()
	needle := []byte(turnUUID)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if !bytes.Contains(line, needle) {
			continue // most lines: skip the decode
		}
		var rec transcriptTurnRecord
		if json.Unmarshal(line, &rec) != nil || rec.UUID != turnUUID || rec.IsSidechain {
			continue
		}
		if rec.Type != "assistant" {
			return nil, fmt.Errorf("turn %s is a %s record, not an assistant reply", turnUUID, rec.Type)
		}
		text := comms.TrimBlank(transcriptText(rec.Message.Content))
		if text == "" {
			return nil, fmt.Errorf("turn %s holds no text", turnUUID)
		}
		var ts string
		_ = json.Unmarshal(rec.Timestamp, &ts) // a non-string timestamp leaves the field empty, as classifyTranscriptTail does
		return &ResponseOutput{Tool: "claude", Role: "assistant", Content: text, Timestamp: ts,
			SessionID: sessionID, AssistantUUID: turnUUID}, nil
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("reading transcript %s: %w", path, err)
	}
	return nil, fmt.Errorf("%w: %s is not in transcript %s (a /clear starts a new transcript)", ErrTurnNotFound, turnUUID, path)
}
