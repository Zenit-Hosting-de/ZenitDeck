package alerts

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestK8sRulesConfigUnmarshal: a configured rules list replaces the default
// rules as a whole (no fields of a default rule leak into a configured rule),
// other fields keep their defaults and unknown fields are rejected.
func TestK8sRulesConfigUnmarshal(t *testing.T) {
	tests := []struct {
		name       string
		json       string
		wantErr    string
		wantRules  int
		wantReason []string
		wantDays   int
		wantEval   string
	}{
		{name: "empty keeps defaults", json: `{}`, wantRules: len(DefaultK8sRules()), wantReason: []string{"CrashLoopBackOff"}, wantEval: "1m0s"},
		{name: "rules replace defaults", json: `{"rules":[{"name":"x","kind":"k8s_pod_crashloop","severity":"warning","enabled":true,"send_resolved":false}]}`,
			wantRules: 1, wantReason: nil, wantEval: "1m0s"},
		{name: "interval only", json: `{"evaluation_interval":"30s"}`, wantRules: len(DefaultK8sRules()), wantReason: []string{"CrashLoopBackOff"}, wantEval: "30s"},
		{name: "empty rules list", json: `{"rules":[]}`, wantRules: 0, wantEval: "1m0s"},
		{name: "unknown field", json: `{"bogus":1}`, wantErr: "unknown field"},
		{name: "unknown rule field", json: `{"rules":[{"nme":"x"}]}`, wantErr: "unknown field"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := DefaultK8sRulesConfig()
			err := json.Unmarshal([]byte(tt.json), &c)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(c.Rules) != tt.wantRules || c.EvaluationInterval.String() != tt.wantEval {
				t.Fatalf("rules %d interval %s, want %d %s", len(c.Rules), c.EvaluationInterval.String(), tt.wantRules, tt.wantEval)
			}
			if tt.wantRules == 0 {
				return
			}
			var crash *K8sRule
			for i := range c.Rules {
				if c.Rules[i].Kind == K8sKindPodCrashLoop {
					crash = &c.Rules[i]
				}
			}
			if crash == nil || strings.Join(crash.Reasons, ",") != strings.Join(tt.wantReason, ",") || crash.DaysLeft != tt.wantDays {
				t.Fatalf("crashloop rule %+v, want reasons %v", crash, tt.wantReason)
			}
		})
	}
}
