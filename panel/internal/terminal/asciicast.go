package terminal

import (
	"bytes"
	"encoding/json"
	"strconv"
	"time"
	"unicode/utf8"
)

// asciicast v2 (https://docs.asciinema.org/manual/asciicast/v2/): a JSON
// header line followed by one JSON array per event: [time, code, data].
// Codes used here: "o" output, "i" input, "r" resize ("COLSxROWS"), "m" marker.

// CastHeader is the first line of an asciicast v2 recording.
type CastHeader struct {
	Version   int               `json:"version"`
	Width     uint32            `json:"width"`
	Height    uint32            `json:"height"`
	Timestamp int64             `json:"timestamp"`
	Title     string            `json:"title,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
}

// Event codes.
const (
	EventOutput = "o"
	EventInput  = "i"
	EventResize = "r"
	EventMarker = "m"
)

func encodeHeader(h CastHeader) []byte {
	h.Version = 2
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(h) // cannot fail for this type; Encode appends '\n'
	return b.Bytes()
}

// encodeEvent renders one event line. Invalid UTF-8 in data is replaced by
// U+FFFD (encoding/json does that for strings).
func encodeEvent(elapsed time.Duration, code, data string) []byte {
	var b bytes.Buffer
	b.WriteByte('[')
	b.WriteString(strconv.FormatFloat(elapsed.Seconds(), 'f', 6, 64))
	b.WriteString(`, "`)
	b.WriteString(code)
	b.WriteString(`", `)
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(data) // appends '\n'
	b.Truncate(b.Len() - 1)
	b.WriteString("]\n")
	return b.Bytes()
}

// utf8Carry splits a byte stream into valid UTF-8 pieces, holding back an
// incomplete multi-byte sequence at the end of a frame until the next frame
// (terminal output is split at arbitrary byte boundaries).
type utf8Carry struct{ pending []byte }

// next returns the text that can be emitted now.
func (c *utf8Carry) next(data []byte) string {
	buf := data
	if len(c.pending) > 0 {
		buf = make([]byte, 0, len(c.pending)+len(data))
		buf = append(buf, c.pending...)
		buf = append(buf, data...)
	}
	c.pending = nil
	// Look at most 3 bytes back for the start of an incomplete rune.
	for i := len(buf) - 1; i >= 0 && i >= len(buf)-3; i-- {
		if utf8.RuneStart(buf[i]) {
			if !utf8.FullRune(buf[i:]) {
				c.pending = append([]byte(nil), buf[i:]...)
				buf = buf[:i]
			}
			break
		}
	}
	return string(buf)
}

// flush returns whatever is held back (rendered as U+FFFD when encoded).
func (c *utf8Carry) flush() string {
	s := string(c.pending)
	c.pending = nil
	return s
}
