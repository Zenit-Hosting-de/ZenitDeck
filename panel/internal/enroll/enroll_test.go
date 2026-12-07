package enroll

import "testing"

func TestSanitizeName(t *testing.T) {
	tests := []struct{ in, want string }{
		{"web01", "web01"},
		{"Web01.Example.ORG", "web01.example.org"},
		{"my_host name", "my-host-name"},
		{"---", ""},
		{"", ""},
	}
	for _, tt := range tests {
		if got := SanitizeName(tt.in); got != tt.want {
			t.Errorf("SanitizeName(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestValidateLabels(t *testing.T) {
	tests := []struct {
		name    string
		labels  map[string]string
		wantErr bool
	}{
		{"ok", map[string]string{"env": "prod", "zenitdeck.io/role": "game"}, false},
		{"bad key", map[string]string{"bad key": "x"}, true},
		{"empty key", map[string]string{"": "x"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := ValidateLabels(tt.labels); (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
		})
	}
}
