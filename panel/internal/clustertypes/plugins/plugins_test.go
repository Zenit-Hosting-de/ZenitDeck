package plugins

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/clustertools"
	ct "github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/clustertools/clustertoolstest"
)

func TestRegister(t *testing.T) {
	p, err := New(clustertools.DefaultConfig(), ct.NewFake())
	if err != nil {
		t.Fatal(err)
	}
	r := clustertypes.DefaultRegistry()
	if err := p.Register(r); err != nil {
		t.Fatal(err)
	}
	if err := p.Register(r); err == nil {
		t.Fatal("double registration must fail")
	}
	var types []string
	for _, pr := range r.Providers() {
		types = append(types, pr.Type())
		var schema map[string]any
		if err := json.Unmarshal(pr.ConfigSchema(), &schema); err != nil {
			t.Fatalf("%s schema: %v", pr.Type(), err)
		}
		if !pr.Capabilities().Status {
			t.Fatalf("%s without status", pr.Type())
		}
	}
	for _, want := range Types {
		if !slices.Contains(types, want) {
			t.Fatalf("%s not registered (%v)", want, types)
		}
		if _, ok := p.Reporter(want); !ok {
			t.Fatalf("reporter %s", want)
		}
	}
	if _, ok := p.Reporter("generic"); ok {
		t.Fatal("generic is no plugin")
	}
	if _, err := New(clustertools.DefaultConfig(), nil); err == nil {
		t.Fatal("agent required")
	}
}
