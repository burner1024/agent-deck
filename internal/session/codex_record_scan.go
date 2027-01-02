package session

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// codexRecordScanner reads one rollout line as json.Unmarshal reads it into a
// codexRolloutRecord, in bounded memory however long the line is: it checks
// the whole line's JSON syntax and keeps only the string values of the
// record's fields, wherever in the line they are. encoding/json buffers a whole
// value before decoding it, so a line of many MiB would be held in full.
//
// It matches json.Unmarshal of the line with its outer ASCII white space
// trimmed (FuzzCodexRecordScanner): a syntax error, a non-object line, or a
// field of the wrong JSON type makes no record; a key matches a field case
// insensitively; a repeated field keeps its last value; null leaves a field as
// it was. The one addition is a bound: a kept field value longer than
// codexFieldValueMaxBytes is an error, never a guess.
type codexRecordScanner struct {
	record  codexRolloutRecord
	stack   []codexContainer
	state   codexScanState
	number  codexNumberState
	literal string // what is left of the literal being read
	hex     int    // \u digits left
	target  codexField
	inKey   bool
	keep    bool   // the string being read is kept
	raw     []byte // the kept string, with its quotes
	over    bool   // the kept string outgrew its bound
	long    string // a field whose value outgrew its bound
	invalid bool
}

const (
	codexFieldValueMaxBytes = 4 << 10
	codexFieldKeyMaxBytes   = 256   // every spelling of a field name fits
	codexJSONMaxDepth       = 10000 // encoding/json's nesting limit
)

// codexScanState is where the scanner is: before a value, after '[', after
// '{', after ',' in an object, after a key, after a value in a container,
// inside a string, an escape, a \u escape, a number or a literal, or after
// the line's value.
type codexScanState uint8

const (
	codexScanValue codexScanState = iota
	codexScanArrayStart
	codexScanObjectStart
	codexScanKey
	codexScanColon
	codexScanAfterValue
	codexScanString
	codexScanEscape
	codexScanUnicode
	codexScanNumber
	codexScanLiteral
	codexScanDone
)

type codexNumberState uint8

const (
	codexNumberMinus codexNumberState = iota
	codexNumberZero
	codexNumberInt
	codexNumberDot
	codexNumberFrac
	codexNumberE
	codexNumberESign
	codexNumberExp
)

// codexField is what a value is for: a field of codexRolloutRecord, or none.
type codexField uint8

const (
	codexFieldNone codexField = iota
	codexFieldTimestamp
	codexFieldType
	codexFieldPayload
	codexFieldPayloadType
	codexFieldRole
	codexFieldTurnID
	codexFieldLastAgentMessage
	codexFieldItem
	codexFieldItemType
)

// codexContainer is an open object or array.
type codexContainer struct {
	object bool
	record bool       // the object is the line, its payload or its item
	of     codexField // for a record object: codexFieldNone for the line, else the field it is
}

func (f codexField) String() string {
	return [...]string{"", "timestamp", "type", "payload", "payload type", "role", "turn id", "last agent message", "item", "item type"}[f]
}

// codexRecordKey is the field key names in the record object that is the
// value of of (codexFieldNone for the line itself), or codexFieldNone. Like
// json.Unmarshal it matches case insensitively.
func codexRecordKey(of codexField, key string) codexField {
	var fields []codexField
	switch of {
	case codexFieldNone:
		fields = []codexField{codexFieldTimestamp, codexFieldType, codexFieldPayload}
	case codexFieldPayload:
		fields = []codexField{codexFieldPayloadType, codexFieldRole, codexFieldTurnID, codexFieldLastAgentMessage, codexFieldItem}
	case codexFieldItem:
		fields = []codexField{codexFieldItemType}
	}
	for _, f := range fields {
		name := [...]string{"", "timestamp", "type", "payload", "type", "role", "turn_id", "last_agent_message", "item", "type"}[f]
		if strings.EqualFold(key, name) {
			return f
		}
	}
	return codexFieldNone
}

// keptString reports whether a string value for f is kept.
func (f codexField) keptString() bool {
	switch f {
	case codexFieldTimestamp, codexFieldType, codexFieldPayloadType, codexFieldRole, codexFieldTurnID, codexFieldItemType:
		return true
	}
	return false
}

func isJSONSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

// isOuterSpace is the ASCII white space bytes.TrimSpace removes around a line.
func isOuterSpace(c byte) bool { return isJSONSpace(c) || c == '\v' || c == '\f' }

func isHexDigit(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func (s *codexRecordScanner) feed(p []byte) {
	for i := 0; i < len(p) && !s.invalid; i++ {
		c := p[i]
		switch s.state {
		case codexScanString:
			j := i
			for j < len(p) && p[j] != '"' && p[j] != '\\' && p[j] >= 0x20 {
				j++
			}
			s.keepBytes(p[i:j])
			if j == len(p) {
				i = j
				continue
			}
			i, c = j, p[j]
			s.keepBytes(p[j : j+1])
			switch c {
			case '"':
				s.endString()
			case '\\':
				s.state = codexScanEscape
			default:
				s.invalid = true // a control character
			}
		case codexScanEscape:
			s.keepBytes(p[i : i+1])
			switch c {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				s.state = codexScanString
			case 'u':
				s.hex, s.state = 4, codexScanUnicode
			default:
				s.invalid = true
			}
		case codexScanUnicode:
			s.keepBytes(p[i : i+1])
			if !isHexDigit(c) {
				s.invalid = true
			}
			if s.hex--; s.hex == 0 {
				s.state = codexScanString
			}
		case codexScanValue:
			if isJSONSpace(c) || (len(s.stack) == 0 && isOuterSpace(c)) {
				continue
			}
			s.beginValue(c)
		case codexScanArrayStart:
			switch {
			case isJSONSpace(c):
			case c == ']':
				s.close()
			default:
				s.beginValue(c)
			}
		case codexScanObjectStart, codexScanKey:
			switch {
			case isJSONSpace(c):
			case c == '}' && s.state == codexScanObjectStart:
				s.close()
			case c == '"':
				s.beginString(true)
			default:
				s.invalid = true
			}
		case codexScanColon:
			switch {
			case isJSONSpace(c):
			case c == ':':
				s.state = codexScanValue
			default:
				s.invalid = true
			}
		case codexScanAfterValue:
			top := s.stack[len(s.stack)-1]
			switch {
			case isJSONSpace(c):
			case c == ',' && top.object:
				s.state = codexScanKey
			case c == ',':
				s.target, s.state = codexFieldNone, codexScanValue
			case c == '}' && top.object, c == ']' && !top.object:
				s.close()
			default:
				s.invalid = true
			}
		case codexScanNumber:
			if s.numberByte(c) {
				continue
			}
			if !s.numberComplete() {
				s.invalid = true
				continue
			}
			s.afterValue()
			i-- // c follows the number: read it again after the value
		case codexScanLiteral:
			if c != s.literal[0] {
				s.invalid = true
				continue
			}
			if s.literal = s.literal[1:]; s.literal == "" {
				s.afterValue()
			}
		case codexScanDone:
			if !isOuterSpace(c) {
				s.invalid = true
			}
		}
	}
}

// beginValue starts the value c opens, for s.target. A value of a JSON type
// its field cannot hold makes the line no record, as in json.Unmarshal.
func (s *codexRecordScanner) beginValue(c byte) {
	line := len(s.stack) == 0
	target := s.target
	if line {
		target = codexFieldNone
	}
	structTarget := line || target == codexFieldPayload || target == codexFieldItem
	scalarTarget := structTarget || target.keptString() || target == codexFieldLastAgentMessage
	switch {
	case c == '{':
		if scalarTarget && !structTarget {
			s.invalid = true
			return
		}
		s.push(codexContainer{object: true, of: target, record: structTarget})
		s.state = codexScanObjectStart
	case c == '[':
		if scalarTarget {
			s.invalid = true
			return
		}
		s.push(codexContainer{})
		s.state = codexScanArrayStart
	case c == '"':
		if structTarget {
			s.invalid = true
			return
		}
		s.beginString(false)
	case c == 'n':
		s.literal, s.state = "ull", codexScanLiteral
	case c == 't' || c == 'f':
		if scalarTarget {
			s.invalid = true
			return
		}
		s.literal, s.state = "rue", codexScanLiteral
		if c == 'f' {
			s.literal = "alse"
		}
	case c == '-' || c >= '0' && c <= '9':
		if scalarTarget {
			s.invalid = true
			return
		}
		switch c {
		case '-':
			s.number = codexNumberMinus
		case '0':
			s.number = codexNumberZero
		default:
			s.number = codexNumberInt
		}
		s.state = codexScanNumber
	default:
		s.invalid = true
	}
}

func (s *codexRecordScanner) push(c codexContainer) {
	if s.stack = append(s.stack, c); len(s.stack) > codexJSONMaxDepth {
		s.invalid = true
	}
}

func (s *codexRecordScanner) close() {
	s.stack = s.stack[:len(s.stack)-1]
	s.afterValue()
}

func (s *codexRecordScanner) afterValue() {
	s.target = codexFieldNone
	if len(s.stack) == 0 {
		s.state = codexScanDone
	} else {
		s.state = codexScanAfterValue
	}
}

func (s *codexRecordScanner) beginString(key bool) {
	s.inKey, s.over, s.raw = key, false, s.raw[:0]
	s.keep = (key && s.stack[len(s.stack)-1].record) || (!key && s.target.keptString())
	s.keepBytes([]byte{'"'})
	s.state = codexScanString
}

func (s *codexRecordScanner) keepBytes(b []byte) {
	if !s.keep || s.over {
		return
	}
	limit := codexFieldValueMaxBytes
	if s.inKey {
		limit = codexFieldKeyMaxBytes
	}
	if len(s.raw)+len(b) > limit {
		s.over = true
		return
	}
	s.raw = append(s.raw, b...)
}

func (s *codexRecordScanner) endString() {
	if s.inKey {
		s.target, s.state = codexFieldNone, codexScanColon
		var key string
		if !s.keep || s.over || json.Unmarshal(s.raw, &key) != nil {
			return // a longer key spells no field name
		}
		s.target = codexRecordKey(s.stack[len(s.stack)-1].of, key)
		return
	}
	if s.keep {
		var value string
		switch {
		case s.over:
			s.long = s.target.String()
		case json.Unmarshal(s.raw, &value) != nil:
			s.invalid = true
		default:
			*s.fieldPtr(s.target) = value
		}
	}
	s.afterValue()
}

// fieldPtr is the record field a kept string value is for.
func (s *codexRecordScanner) fieldPtr(f codexField) *string {
	switch f {
	case codexFieldTimestamp:
		return &s.record.Timestamp
	case codexFieldType:
		return &s.record.Type
	case codexFieldPayloadType:
		return &s.record.Payload.Type
	case codexFieldRole:
		return &s.record.Payload.Role
	case codexFieldTurnID:
		return &s.record.Payload.TurnID
	}
	return &s.record.Payload.Item.Type
}

// numberByte reads c as part of a number and reports whether it was; false
// means c follows the number.
func (s *codexRecordScanner) numberByte(c byte) bool {
	digit := c >= '0' && c <= '9'
	next, ok := s.number, true
	switch s.number {
	case codexNumberMinus:
		next, ok = codexNumberInt, digit
		if c == '0' {
			next = codexNumberZero
		}
	case codexNumberZero:
		next, ok = s.afterDigits(c, false)
	case codexNumberInt:
		next, ok = s.afterDigits(c, true)
	case codexNumberDot:
		next, ok = codexNumberFrac, digit
	case codexNumberFrac:
		switch {
		case digit:
		case c == 'e' || c == 'E':
			next = codexNumberE
		default:
			return false
		}
	case codexNumberE:
		switch {
		case c == '+' || c == '-':
			next = codexNumberESign
		default:
			next, ok = codexNumberExp, digit
		}
	case codexNumberESign:
		next, ok = codexNumberExp, digit
	case codexNumberExp:
		if !digit {
			return false
		}
	}
	if !ok {
		if s.numberComplete() {
			return false
		}
		s.invalid = true
		return true
	}
	s.number = next
	return true
}

// afterDigits is the step after an integer part: more digits (when it may
// have them), a fraction or an exponent; ok is false for anything else.
func (s *codexRecordScanner) afterDigits(c byte, moreDigits bool) (codexNumberState, bool) {
	switch {
	case moreDigits && c >= '0' && c <= '9':
		return codexNumberInt, true
	case c == '.':
		return codexNumberDot, true
	case c == 'e' || c == 'E':
		return codexNumberE, true
	}
	return s.number, false
}

func (s *codexRecordScanner) numberComplete() bool {
	switch s.number {
	case codexNumberZero, codexNumberInt, codexNumberFrac, codexNumberExp:
		return true
	}
	return false
}

// result is the record once the whole line was fed. ok is false when the
// line is no record; err names a kept field that outgrew its bound.
func (s *codexRecordScanner) result(offset, length int64) (codexRolloutRecord, bool, error) {
	if s.invalid || s.state != codexScanDone {
		return codexRolloutRecord{}, false, nil
	}
	if s.long != "" {
		return codexRolloutRecord{}, false, fmt.Errorf("Codex rollout record at byte %d (%d bytes) has a %s longer than %d bytes",
			offset, length, s.long, codexFieldValueMaxBytes)
	}
	return s.record, true, nil
}

// scanCodexRecord reads the line [start, start+length) of r with a
// codexRecordScanner.
func scanCodexRecord(r io.ReaderAt, start, length int64) (codexRolloutRecord, bool, error) {
	s := &codexRecordScanner{raw: make([]byte, 0, 64)}
	buf := make([]byte, min(length, codexTurnReadChunkBytes))
	for pos, end := start, start+length; pos < end && !s.invalid; {
		chunk := buf[:min(int64(len(buf)), end-pos)]
		if _, err := r.ReadAt(chunk, pos); err != nil {
			return codexRolloutRecord{}, false, err
		}
		s.feed(chunk)
		pos += int64(len(chunk))
	}
	return s.result(start, length)
}
