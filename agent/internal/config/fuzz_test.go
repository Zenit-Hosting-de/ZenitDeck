package config

import "testing"

// FuzzParse: any agent.json either fails to parse or yields a valid
// configuration.
func FuzzParse(f *testing.F) {
	f.Add([]byte(`{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}}`))
	f.Add([]byte(`{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"},
		"policy": {"files": {"enabled": true, "allowed_roots": ["/srv", "/../etc"]}}, "metrics": {"interval_seconds": -1}}`))
	f.Add([]byte(`{}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		cfg, err := Parse(data)
		if err != nil {
			return
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("parsed config does not validate: %v", err)
		}
	})
}
