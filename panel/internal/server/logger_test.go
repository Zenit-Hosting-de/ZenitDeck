package server

import (
	"bytes"
	"strings"
	"testing"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/config"
)

func TestNewLogger(t *testing.T) {
	tests := []struct {
		name      string
		cfg       config.LogConfig
		wantErr   bool
		wantJSON  bool
		wantDebug bool
	}{
		{"json info", config.LogConfig{Level: "info", Format: "json"}, false, true, false},
		{"text debug", config.LogConfig{Level: "debug", Format: "text"}, false, false, true},
		{"bad level", config.LogConfig{Level: "loud", Format: "json"}, true, false, false},
		{"bad format", config.LogConfig{Level: "info", Format: "xml"}, true, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			log, err := NewLogger(tt.cfg, &buf)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
			if err != nil {
				return
			}
			log.Debug("dbg")
			log.Info("hello")
			out := buf.String()
			if strings.HasPrefix(out, "{") != tt.wantJSON {
				t.Errorf("json = %v, output %q", !tt.wantJSON, out)
			}
			if strings.Contains(out, "dbg") != tt.wantDebug {
				t.Errorf("debug output = %v, output %q", !tt.wantDebug, out)
			}
		})
	}
}
