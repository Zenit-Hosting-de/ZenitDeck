package alerts

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

var (
	k8sC1 = uuid.MustParse("11111111-1111-1111-1111-111111111111")
	k8sC2 = uuid.MustParse("22222222-2222-2222-2222-222222222222")
)

func TestK8sRulesConfigValidate(t *testing.T) {
	ok := func() K8sRulesConfig { var c K8sRulesConfig; c.Defaults(); return c }
	tests := []struct {
		name    string
		mod     func(c *K8sRulesConfig)
		wantErr string
	}{
		{name: "defaults", mod: func(*K8sRulesConfig) {}},
		{name: "unknown kind", mod: func(c *K8sRulesConfig) { c.Rules[0].Kind = "k8s_foo" }, wantErr: "unknown kind"},
		{name: "bad severity", mod: func(c *K8sRulesConfig) { c.Rules[0].Severity = "fatal" }, wantErr: "severity"},
		{name: "duplicate name", mod: func(c *K8sRulesConfig) { c.Rules[1].Name = c.Rules[0].Name }, wantErr: "duplicate"},
		{name: "bad name", mod: func(c *K8sRulesConfig) { c.Rules[0].Name = "<script>" }, wantErr: "name"},
		{name: "unknown reason", mod: func(c *K8sRulesConfig) { c.Rules[2].Reasons = []string{"Boom"} }, wantErr: "pod reason"},
		{name: "reasons on wrong kind", mod: func(c *K8sRulesConfig) { c.Rules[0].Reasons = []string{"CrashLoopBackOff"} }, wantErr: "reasons"},
		{name: "namespaces on node rule", mod: func(c *K8sRulesConfig) { c.Rules[1].Namespaces = []string{"app"} }, wantErr: "namespaces"},
		{name: "invalid namespace", mod: func(c *K8sRulesConfig) { c.Rules[2].Namespaces = []string{"App_1"} }, wantErr: "namespace"},
		{name: "days_left range", mod: func(c *K8sRulesConfig) { c.Rules[4].DaysLeft = 400 }, wantErr: "days_left"},
		{name: "days_left wrong kind", mod: func(c *K8sRulesConfig) { c.Rules[0].DaysLeft = 3 }, wantErr: "days_left"},
		{name: "short repeat", mod: func(c *K8sRulesConfig) { c.Rules[0].RepeatIntervalSeconds = 60 }, wantErr: "repeat"},
		{name: "interval", mod: func(c *K8sRulesConfig) { c.EvaluationInterval = Duration{Duration: time.Second} }, wantErr: "evaluation_interval"},
		{name: "defaults filled", mod: func(c *K8sRulesConfig) { c.Rules[2].Reasons = nil; c.Rules[4].DaysLeft = 0 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := ok()
			tt.mod(&c)
			err := c.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				if len(c.Rules[2].Reasons) == 0 || c.Rules[4].DaysLeft == 0 {
					t.Fatal("defaults not filled")
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestK8sRuleObserve(t *testing.T) {
	st := K8sClusterState{ClusterID: k8sC1, ClusterName: "prod", Known: true, Findings: []K8sFinding{
		{Kind: FindingNodeNotReady, Name: "w-1", Reason: "KubeletNotReady"},
		{Kind: FindingPodCrashLoop, Namespace: "app", Name: "web-1", Reason: "CrashLoopBackOff", Value: 7},
		{Kind: FindingPodCrashLoop, Namespace: "kube-system", Name: "dns", Reason: "CrashLoopBackOff", Value: 2},
		{Kind: FindingPodImagePull, Namespace: "app", Name: "web-2", Reason: "ImagePullBackOff"},
		{Kind: FindingPVCPending, Namespace: "db", Name: "data-0"},
		{Kind: FindingCertExpiry, Name: "kube-root-ca.crt", Value: 5},
		{Kind: FindingCertExpiry, Name: "k3s-serving", Value: 60},
	}}
	unreach := K8sClusterState{ClusterID: k8sC1, ClusterName: "prod", Known: true, Findings: []K8sFinding{{Kind: FindingClusterUnreachable, Message: "timeout"}}}
	tests := []struct {
		name  string
		rule  K8sRule
		st    K8sClusterState
		wantO []string
	}{
		{name: "node not ready", rule: K8sRule{Name: "n", Kind: K8sKindNodeNotReady}, st: st, wantO: []string{"w-1"}},
		{name: "crashloop default reason", rule: K8sRule{Name: "c", Kind: K8sKindPodCrashLoop, Reasons: []string{"CrashLoopBackOff"}}, st: st,
			wantO: []string{"app/web-1", "kube-system/dns"}},
		{name: "crashloop excluded namespace", rule: K8sRule{Name: "c", Kind: K8sKindPodCrashLoop, Reasons: []string{"CrashLoopBackOff"},
			ExcludeNamespaces: []string{"kube-system"}}, st: st, wantO: []string{"app/web-1"}},
		{name: "crashloop with image pull", rule: K8sRule{Name: "c", Kind: K8sKindPodCrashLoop, Reasons: []string{"CrashLoopBackOff", "ImagePullBackOff"},
			Namespaces: []string{"app"}}, st: st, wantO: []string{"app/web-1", "app/web-2"}},
		{name: "pvc pending", rule: K8sRule{Name: "p", Kind: K8sKindPVCPending}, st: st, wantO: []string{"db/data-0"}},
		{name: "cert expiry under threshold", rule: K8sRule{Name: "e", Kind: K8sKindCertExpiry, DaysLeft: 14}, st: st, wantO: []string{"kube-root-ca.crt"}},
		{name: "cert expiry wide threshold", rule: K8sRule{Name: "e", Kind: K8sKindCertExpiry, DaysLeft: 90}, st: st,
			wantO: []string{"kube-root-ca.crt", "k3s-serving"}},
		{name: "cluster reachable", rule: K8sRule{Name: "u", Kind: K8sKindClusterUnreachable}, st: st},
		{name: "cluster unreachable", rule: K8sRule{Name: "u", Kind: K8sKindClusterUnreachable}, st: unreach, wantO: []string{""}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, o := range tt.rule.Observe(tt.st) {
				got = append(got, o.Object)
				if o.Fingerprint != K8sFingerprint(tt.rule.Name, tt.st.ClusterID, o.Object) {
					t.Error("fingerprint mismatch")
				}
			}
			slices.Sort(got)
			want := slices.Clone(tt.wantO)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("objects = %q, want %q", got, want)
			}
		})
	}
	if K8sFingerprint("a", k8sC1, "x") == K8sFingerprint("a", k8sC2, "x") || K8sFingerprint("a", k8sC1, "x") == K8sFingerprint("b", k8sC1, "x") {
		t.Fatal("fingerprints collide")
	}
}

// --- fakes ---------------------------------------------------------------------

type fakeK8sStore struct {
	mu     sync.Mutex
	alerts map[uuid.UUID]*sqlc.K8sAlert
}

func newFakeK8sStore() *fakeK8sStore { return &fakeK8sStore{alerts: map[uuid.UUID]*sqlc.K8sAlert{}} }

func (f *fakeK8sStore) ListOpenK8sAlerts(context.Context) ([]sqlc.K8sAlert, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []sqlc.K8sAlert
	for _, a := range f.alerts {
		if a.State != StateResolved {
			out = append(out, *a)
		}
	}
	return out, nil
}

func (f *fakeK8sStore) InsertK8sAlert(_ context.Context, p sqlc.InsertK8sAlertParams) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.alerts[p.ID] = &sqlc.K8sAlert{ID: p.ID, Rule: p.Rule, Kind: p.Kind, K8sClusterID: p.K8sClusterID, Object: p.Object,
		Fingerprint: p.Fingerprint, State: p.State, Severity: p.Severity, StartedAt: p.StartedAt, FiringAt: p.FiringAt,
		LastSeenAt: p.LastSeenAt, Value: p.Value, Details: p.Details}
	return nil
}

func (f *fakeK8sStore) UpdateK8sAlert(_ context.Context, p sqlc.UpdateK8sAlertParams) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.alerts[p.ID]
	if a == nil {
		return 0, nil
	}
	a.State, a.Severity, a.FiringAt, a.ResolvedAt, a.LastSeenAt = p.State, p.Severity, p.FiringAt, p.ResolvedAt, p.LastSeenAt
	a.LastNotifiedAt, a.NotifyCount, a.Value, a.Details = p.LastNotifiedAt, p.NotifyCount, p.Value, p.Details
	return 1, nil
}

func (f *fakeK8sStore) DeleteK8sAlert(_ context.Context, id uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.alerts, id)
	return nil
}

func (f *fakeK8sStore) DeleteResolvedK8sAlertsBefore(_ context.Context, before *time.Time) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for id, a := range f.alerts {
		if a.State == StateResolved && a.ResolvedAt.Before(*before) {
			delete(f.alerts, id)
			n++
		}
	}
	return n, nil
}

// states returns "rule|object|state" of all alerts.
func (f *fakeK8sStore) states() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, a := range f.alerts {
		out = append(out, a.Rule+"|"+a.Object+"|"+a.State)
	}
	slices.Sort(out)
	return out
}

type fakeK8sSource struct{ states []K8sClusterState }

func (f *fakeK8sSource) K8sClusterStates(context.Context) ([]K8sClusterState, error) {
	return f.states, nil
}

func TestK8sEvaluator(t *testing.T) {
	ch := uuid.MustParse("33333333-3333-3333-3333-333333333333")
	rules := []K8sRule{
		{Name: "notready", Kind: K8sKindNodeNotReady, Severity: SeverityCritical, Enabled: true, ForSeconds: 120,
			ChannelIDs: []uuid.UUID{ch}, SendResolved: true, RepeatIntervalSeconds: 600},
		{Name: "unreach", Kind: K8sKindClusterUnreachable, Severity: SeverityCritical, Enabled: true, ChannelIDs: []uuid.UUID{ch}},
		{Name: "cert", Kind: K8sKindCertExpiry, Severity: SeverityWarning, Enabled: true, DaysLeft: 14, ClusterIDs: []uuid.UUID{k8sC2}},
	}
	notReady := func(nodes ...string) K8sClusterState {
		st := K8sClusterState{ClusterID: k8sC1, ClusterName: "prod", Known: true}
		for _, n := range nodes {
			st.Findings = append(st.Findings, K8sFinding{Kind: FindingNodeNotReady, Name: n})
		}
		return st
	}
	type step struct {
		advance   time.Duration
		states    []K8sClusterState
		wantState []string
		wantNotes []string // cumulative kinds
	}
	tests := []struct {
		name  string
		steps []step
	}{
		{name: "pending, firing, repeat, resolved", steps: []step{
			{states: []K8sClusterState{notReady("w-1")}, wantState: []string{"notready|w-1|pending"}},
			{advance: time.Minute, states: []K8sClusterState{notReady("w-1")}, wantState: []string{"notready|w-1|pending"}},
			{advance: time.Minute, states: []K8sClusterState{notReady("w-1")}, wantState: []string{"notready|w-1|firing"},
				wantNotes: []string{MsgFiring}},
			{advance: 5 * time.Minute, states: []K8sClusterState{notReady("w-1")}, wantState: []string{"notready|w-1|firing"},
				wantNotes: []string{MsgFiring}},
			{advance: 6 * time.Minute, states: []K8sClusterState{notReady("w-1")}, wantState: []string{"notready|w-1|firing"},
				wantNotes: []string{MsgFiring, MsgRepeat}},
			{advance: time.Minute, states: []K8sClusterState{notReady()}, wantState: []string{"notready|w-1|resolved"},
				wantNotes: []string{MsgFiring, MsgRepeat, MsgResolved}},
		}},
		{name: "pending cleared is deleted", steps: []step{
			{states: []K8sClusterState{notReady("w-1")}, wantState: []string{"notready|w-1|pending"}},
			{advance: time.Minute, states: []K8sClusterState{notReady()}},
		}},
		{name: "unknown state keeps alerts", steps: []step{
			{states: []K8sClusterState{notReady("w-1")}, wantState: []string{"notready|w-1|pending"}},
			{advance: 3 * time.Minute, states: []K8sClusterState{{ClusterID: k8sC1, Known: false}}, wantState: []string{"notready|w-1|pending"}},
			{advance: time.Minute, states: nil, wantState: []string{"notready|w-1|pending"}},
			{advance: time.Minute, states: []K8sClusterState{notReady("w-1")}, wantState: []string{"notready|w-1|firing"}, wantNotes: []string{MsgFiring}},
		}},
		{name: "unreachable fires immediately, no resolved message", steps: []step{
			{states: []K8sClusterState{{ClusterID: k8sC1, ClusterName: "prod", Known: true,
				Findings: []K8sFinding{{Kind: FindingClusterUnreachable}}}}, wantState: []string{"unreach||firing"}, wantNotes: []string{MsgFiring}},
			{advance: time.Minute, states: []K8sClusterState{notReady()}, wantState: []string{"unreach||resolved"}, wantNotes: []string{MsgFiring}},
		}},
		{name: "unreachable cluster keeps node alerts firing", steps: []step{
			{states: []K8sClusterState{notReady("w-1")}, wantState: []string{"notready|w-1|pending"}},
			{advance: 2 * time.Minute, states: []K8sClusterState{notReady("w-1")}, wantState: []string{"notready|w-1|firing"},
				wantNotes: []string{MsgFiring}},
			{advance: time.Minute, states: []K8sClusterState{{ClusterID: k8sC1, ClusterName: "prod", Known: true,
				Incomplete: []string{FindingNodeNotReady, FindingPodCrashLoop, FindingPodImagePull, FindingPodFailed, FindingPVCPending, FindingCertExpiry},
				Findings:   []K8sFinding{{Kind: FindingClusterUnreachable}}}},
				wantState: []string{"notready|w-1|firing", "unreach||firing"}, wantNotes: []string{MsgFiring, MsgFiring}},
			{advance: time.Minute, states: []K8sClusterState{notReady("w-1")},
				wantState: []string{"notready|w-1|firing", "unreach||resolved"}, wantNotes: []string{MsgFiring, MsgFiring}},
			{advance: time.Minute, states: []K8sClusterState{notReady()},
				wantState: []string{"notready|w-1|resolved", "unreach||resolved"}, wantNotes: []string{MsgFiring, MsgFiring, MsgResolved}},
		}},
		{name: "incomplete other kinds still resolve node alerts", steps: []step{
			{advance: 0, states: []K8sClusterState{notReady("w-1")}, wantState: []string{"notready|w-1|pending"}},
			{advance: time.Minute, states: []K8sClusterState{{ClusterID: k8sC1, ClusterName: "prod", Known: true,
				Incomplete: []string{FindingPodCrashLoop, FindingCertExpiry}}}},
		}},
		{name: "since in the past fires at once; cluster filter", steps: []step{
			{states: []K8sClusterState{
				{ClusterID: k8sC1, ClusterName: "prod", Known: true, Findings: []K8sFinding{
					{Kind: FindingNodeNotReady, Name: "w-2", Since: time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC)},
					{Kind: FindingCertExpiry, Name: "ca", Value: 3}}},
				{ClusterID: k8sC2, ClusterName: "stage", Known: true, Findings: []K8sFinding{{Kind: FindingCertExpiry, Name: "ca", Value: 3}}},
			}, wantState: []string{"cert|ca|firing", "notready|w-2|firing"}, wantNotes: []string{MsgFiring}},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clk := newClock()
			st := newFakeK8sStore()
			src := &fakeK8sSource{}
			disp := &fakeDispatcher{}
			cfg := K8sRulesConfig{}
			cfg.Defaults()
			cfg.Rules = slices.Clone(rules)
			e, err := NewK8sEvaluator(cfg, K8sEvaluatorDeps{Store: st, Source: src, Notify: disp, Log: quietLog(),
				PublicURL: "https://panel.example", Now: clk.Now})
			if err != nil {
				t.Fatal(err)
			}
			for i, s := range tt.steps {
				clk.Advance(s.advance)
				src.states = s.states
				if err := e.Evaluate(context.Background()); err != nil {
					t.Fatalf("step %d: %v", i, err)
				}
				if got := st.states(); !slices.Equal(got, s.wantState) {
					t.Fatalf("step %d: states = %q, want %q", i, got, s.wantState)
				}
				if got := disp.kinds(); !slices.Equal(got, s.wantNotes) {
					t.Fatalf("step %d: notes = %q, want %q", i, got, s.wantNotes)
				}
			}
			if len(disp.notes) > 0 {
				n := disp.last()
				if n.Data.Server != "prod" || !strings.HasPrefix(n.Data.Link, "https://panel.example/kubernetes/") || n.Data.Condition == "" {
					t.Errorf("template data = %+v", n.Data)
				}
			}
		})
	}
}

func TestK8sClusterStateEvaluated(t *testing.T) {
	tests := []struct {
		name string
		st   K8sClusterState
		kind string
		want bool
	}{
		{"unknown", K8sClusterState{}, K8sKindNodeNotReady, false},
		{"complete", K8sClusterState{Known: true}, K8sKindPodCrashLoop, true},
		{"pods incomplete", K8sClusterState{Known: true, Incomplete: []string{FindingPodImagePull}}, K8sKindPodCrashLoop, false},
		{"other kind incomplete", K8sClusterState{Known: true, Incomplete: []string{FindingPodFailed}}, K8sKindPVCPending, true},
		{"unreachable rule always evaluated", K8sClusterState{Known: true, Incomplete: []string{FindingNodeNotReady}}, K8sKindClusterUnreachable, true},
		{"certificates incomplete", K8sClusterState{Known: true, Incomplete: []string{FindingCertExpiry}}, K8sKindCertExpiry, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.st.Evaluated(tc.kind); got != tc.want {
				t.Fatalf("Evaluated(%s) = %v, want %v", tc.kind, got, tc.want)
			}
		})
	}
}

func TestK8sEvaluatorRemovedRuleAndCleanup(t *testing.T) {
	clk := newClock()
	st := newFakeK8sStore()
	src := &fakeK8sSource{states: []K8sClusterState{{ClusterID: k8sC1, ClusterName: "prod", Known: true,
		Findings: []K8sFinding{{Kind: FindingPVCPending, Namespace: "db", Name: "d"}}}}}
	cfg := K8sRulesConfig{}
	cfg.Defaults()
	cfg.Rules = []K8sRule{{Name: "pvc", Kind: K8sKindPVCPending, Severity: SeverityWarning, Enabled: true}}
	disp := &fakeDispatcher{}
	e, err := NewK8sEvaluator(cfg, K8sEvaluatorDeps{Store: st, Source: src, Notify: disp, Log: quietLog(), Now: clk.Now})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Evaluate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := st.states(); !slices.Equal(got, []string{"pvc|db/d|firing"}) {
		t.Fatalf("states = %q", got)
	}
	// The rule is disabled: the alert is closed without notification.
	cfg.Rules[0].Enabled = false
	e, _ = NewK8sEvaluator(cfg, K8sEvaluatorDeps{Store: st, Source: src, Notify: disp, Log: quietLog(), Now: clk.Now})
	clk.Advance(time.Minute)
	if err := e.Evaluate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := st.states(); !slices.Equal(got, []string{"pvc|db/d|resolved"}) {
		t.Fatalf("states = %q", got)
	}
	if len(disp.notes) != 0 {
		t.Fatalf("notes = %v", disp.kinds())
	}
	// Past the retention the resolved alert is deleted.
	clk.Advance(cfg.ResolvedRetention.Duration + 2*time.Hour)
	if err := e.Evaluate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := st.states(); len(got) != 0 {
		t.Fatalf("states = %q", got)
	}
}
