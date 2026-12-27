package serviceunits

import (
	"strings"
	"testing"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func TestValidateUnitName(t *testing.T) {
	tests := []struct {
		name string
		ok   bool
	}{
		{"nginx.service", true},
		{"getty@tty1.service", true},
		{"foo@.service", true},
		{"systemd-fsck@dev-disk-by\\x2duuid-1234.service", true},
		{"home.mount", true},
		{"apt-daily.timer", true},
		{"docker.socket", true},
		{"multi-user.target", true},
		{"cups.path", true},
		{"user-1000.slice", false},
		{"sda.device", false},
		{"nginx", false},
		{"", false},
		{"-nginx.service", false},
		{".service", false},
		{"a b.service", false},
		{"a;b.service", false},
		{"a$(x).service", false},
		{"../a.service", false},
		{"a/b.service", false},
		{"a@b@c.service", false},
		{strings.Repeat("a", 248) + ".service", true},
		{strings.Repeat("a", 249) + ".service", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := ValidateUnitName(tt.name); (err == nil) != tt.ok {
				t.Fatalf("ValidateUnitName(%q) = %v", tt.name, err)
			}
		})
	}
}

func TestValidatePatternsAndStates(t *testing.T) {
	tests := []struct {
		name     string
		patterns []string
		states   []string
		ok       bool
	}{
		{"empty", nil, nil, true},
		{"globs", []string{"nginx*.service", "getty@tty?.service", "[ab]*.timer", "*"}, []string{"active", "not-found"}, true},
		{"leading dash", []string{"-*"}, nil, false},
		{"unbalanced bracket", []string{"[ab"}, nil, false},
		{"space", []string{"a b"}, nil, false},
		{"empty pattern", []string{""}, nil, false},
		{"too many patterns", make([]string, MaxPatterns+1), nil, false},
		{"upper state", nil, []string{"Active"}, false},
		{"state with digit", nil, []string{"a1"}, false},
		{"too many states", nil, make([]string, MaxStates+1), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidatePatterns(tt.patterns)
			if err == nil {
				err = ValidateStates(tt.states)
			}
			if (err == nil) != tt.ok {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestValidateJournal(t *testing.T) {
	p := func(v uint32) *uint32 { return &v }
	tests := []struct {
		name   string
		unit   string
		prio   *uint32
		grep   string
		cursor string
		since  *timestamppb.Timestamp
		until  *timestamppb.Timestamp
		ok     bool
	}{
		{name: "empty", ok: true},
		{name: "all set", unit: "nginx.service", prio: p(7), grep: "Fehler äöü", cursor: "s=1;i=2;b=3", since: timestamppb.New(timestamppb.Now().AsTime().Add(-1)), until: timestamppb.Now(), ok: true},
		{name: "prio 8", prio: p(8)},
		{name: "grep invalid utf8", grep: "\xff"},
		{name: "grep tab", grep: "a\tb"},
		{name: "cursor with space", cursor: "s=1 x"},
		{name: "cursor too long", cursor: strings.Repeat("a", MaxCursorLen+1)},
		{name: "bad unit", unit: "x"},
		{name: "until before since", since: timestamppb.Now(), until: &timestamppb.Timestamp{Seconds: 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateJournalFilter(tt.unit, tt.prio, tt.grep)
			if err == nil {
				err = validateCursor(tt.cursor)
			}
			if err == nil {
				err = validateRange(tt.since, tt.until)
			}
			if (err == nil) != tt.ok {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestValidateOperation(t *testing.T) {
	for op := range agentv1.UnitOperation_name {
		err := ValidateOperation(agentv1.UnitOperation(op))
		if (err == nil) != (op != 0) {
			t.Fatalf("op %d: %v", op, err)
		}
	}
	if ValidateOperation(agentv1.UnitOperation(42)) == nil {
		t.Fatal("unknown op accepted")
	}
}

func TestValidateCleanErrors(t *testing.T) {
	dirty := strings.Repeat("a", 63) + "é\x00\xff"
	for name, err := range map[string]error{
		"pattern": ValidatePatterns([]string{dirty}),
		"state":   ValidateStates([]string{dirty}),
	} {
		if err == nil {
			t.Fatalf("%s: expected error", name)
		}
		if !utf8.ValidString(err.Error()) || strings.ContainsRune(err.Error(), 0) {
			t.Fatalf("%s: error not clean UTF-8 without NUL: %q", name, err.Error())
		}
	}
}
