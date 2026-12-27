package journal

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// ParseEntry decodes one line of `journalctl -o json`. journalctl encodes
// field values as a JSON string, as an array of byte values (binary or
// non-UTF-8 data) or, for fields that occur more than once, as an array of
// those; null marks values too large to show. The message is converted to
// valid UTF-8 and capped at MaxMessageBytes.
func ParseEntry(line []byte) (*agentv1.JournalEntry, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(line, &raw); err != nil {
		return nil, err
	}
	field := func(name string) string { return fieldValue(raw[name]) }
	e := &agentv1.JournalEntry{
		Message: capMessage(field("MESSAGE")),
		Cursor:  field("__CURSOR"),
		Unit:    firstNonEmpty(field("_SYSTEMD_UNIT"), field("UNIT"), field("USER_UNIT")),
	}
	e.Identifier = firstNonEmpty(field("SYSLOG_IDENTIFIER"), field("_COMM"))
	if us, err := strconv.ParseInt(field("__REALTIME_TIMESTAMP"), 10, 64); err == nil {
		e.Time = timestamppb.New(time.UnixMicro(us))
	}
	e.Priority = 6 // journald default (info) when PRIORITY is missing
	if p, err := strconv.ParseUint(field("PRIORITY"), 10, 8); err == nil && p <= 7 {
		e.Priority = uint32(p)
	}
	if pid, err := strconv.ParseInt(firstNonEmpty(field("_PID"), field("SYSLOG_PID")), 10, 64); err == nil && pid > 0 {
		e.Pid = pid
	}
	e.Unit = sanitize(e.Unit, 256)
	e.Identifier = sanitize(e.Identifier, 256)
	e.Cursor = sanitize(e.Cursor, MaxCursorLen)
	return e, nil
}

// fieldValue decodes a journal field value in any of its JSON forms.
func fieldValue(r json.RawMessage) string {
	return decodeFieldValue(r, 0)
}

func decodeFieldValue(r json.RawMessage, depth int) string {
	if len(r) == 0 || depth > 1 {
		return ""
	}
	switch r[0] {
	case '"':
		var s string
		if json.Unmarshal(r, &s) == nil {
			return s
		}
	case '[':
		// Either a byte array ([72,105]) or several values (["a","b"] / [[72],[73]]).
		var b []int
		if json.Unmarshal(r, &b) == nil {
			buf := make([]byte, 0, len(b))
			for _, v := range b {
				if v < 0 || v > 255 {
					return ""
				}
				buf = append(buf, byte(v))
			}
			return string(buf)
		}
		if depth > 0 {
			return ""
		}
		var multi []json.RawMessage
		if json.Unmarshal(r, &multi) == nil && len(multi) > 0 {
			return decodeFieldValue(multi[0], depth+1)
		}
	case 'n':
		return "" // null: value omitted by journalctl
	}
	return ""
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// capMessage converts to valid UTF-8 and caps at MaxMessageBytes on a rune boundary.
func capMessage(s string) string { return sanitize(s, MaxMessageBytes) }

func sanitize(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(s) <= limit && utf8.ValidString(s) && strings.IndexByte(s, 0) < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(min(len(s), limit))
	prevInvalid := false
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		if r == utf8.RuneError && size == 1 {
			if prevInvalid {
				continue
			}
			prevInvalid = true
		} else {
			prevInvalid = false
			if r == 0 {
				r = utf8.RuneError
			}
		}
		if b.Len()+utf8.RuneLen(r) > limit {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}

// matcher implements the case-insensitive plain substring filter.
type matcher struct{ needle string }

func newMatcher(grep string) matcher { return matcher{needle: strings.ToLower(grep)} }

func (m matcher) match(e *agentv1.JournalEntry) bool {
	return m.needle == "" || strings.Contains(strings.ToLower(e.GetMessage()), m.needle)
}
