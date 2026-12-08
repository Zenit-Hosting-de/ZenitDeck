package journal

import (
	"testing"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
)

// FuzzParseEntry: journal fields are written by any local process; the
// parsed entry must be marshalable and within the documented limits.
func FuzzParseEntry(f *testing.F) {
	f.Add([]byte(`{"MESSAGE":"hello","__CURSOR":"s=1;i=2","__REALTIME_TIMESTAMP":"1700000000000000","PRIORITY":"3","_SYSTEMD_UNIT":"sshd.service","_PID":"42"}`))
	f.Add([]byte(`{"MESSAGE":[104,255,0,27],"SYSLOG_IDENTIFIER":["a","b"],"_COMM":null,"PRIORITY":"9"}`))
	f.Add([]byte(`{"MESSAGE":[[72],[73]],"UNIT":"\u0000\u001b[31m","__REALTIME_TIMESTAMP":"-99999999999999999"}`))
	f.Fuzz(func(t *testing.T, line []byte) {
		e, err := ParseEntry(line)
		if err != nil {
			return
		}
		if _, err := proto.Marshal(e); err != nil {
			t.Fatalf("entry not marshalable: %v", err)
		}
		if len(e.GetMessage()) > MaxMessageBytes+16 || !utf8.ValidString(e.GetMessage()) {
			t.Fatalf("message not capped/valid: %d bytes", len(e.GetMessage()))
		}
		if len(e.GetCursor()) > MaxCursorLen || len(e.GetUnit()) > 256 || len(e.GetIdentifier()) > 256 {
			t.Fatalf("field too long")
		}
		if e.GetPriority() > 7 {
			t.Fatalf("priority %d", e.GetPriority())
		}
	})
}
