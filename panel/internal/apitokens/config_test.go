package apitokens

import (
	"encoding/json"
	"testing"
	"time"
)

func TestConfigJSON(t *testing.T) {
	var c Config
	if err := json.Unmarshal([]byte(`{"default_ttl":"48h","rate_limit":{"every":"1s","burst":5}}`), &c); err != nil {
		t.Fatal(err)
	}
	c = c.WithDefaults()
	if c.DefaultTTL.Duration != 48*time.Hour || c.RateLimit.Every.Duration != time.Second || c.RateLimit.Burst != 5 || c.MaxTTL != Defaults().MaxTTL {
		t.Fatalf("%+v", c)
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"default_ttl":48}`), &c); err == nil {
		t.Fatal("numeric duration accepted")
	}
}
