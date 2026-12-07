package alerts

import (
	"strings"
	"testing"
	"time"
)

func TestRenderDefaults(t *testing.T) {
	tmpl, err := Templates{}.compile()
	if err != nil {
		t.Fatal(err)
	}
	base := TemplateData{Rule: "CPU hoch", Severity: SeverityCritical, SeverityText: "Kritisch", Server: "web-1",
		Condition: "CPU-Auslastung > 90 %", Value: "95,5 %", StartedAt: "07.12.2026 13:00:00 CET",
		Link: "https://deck/servers/1", Channel: "Ops"}
	tests := []struct {
		name      string
		status    string
		mut       func(d *TemplateData)
		wantTitle string
		wantBody  []string
		notBody   []string
	}{
		{name: "firing", status: MsgFiring, wantTitle: "[Kritisch] CPU hoch – web-1",
			wantBody: []string{"Alarm ausgelöst: CPU hoch", "Server: web-1", "Aktueller Wert: 95,5 %", "https://deck/servers/1"},
			notBody:  []string{"Unit:", "Dateisystem:"}},
		{name: "repeat", status: MsgRepeat, wantTitle: "[Kritisch] CPU hoch – web-1", wantBody: []string{"Alarm besteht weiterhin"}},
		{name: "resolved", status: MsgResolved, mut: func(d *TemplateData) { d.ResolvedAt = "x"; d.Duration = "5 min" },
			wantTitle: "[Behoben] CPU hoch – web-1", wantBody: []string{"Alarm behoben", "Dauer 5 min"}},
		{name: "test", status: MsgTest, wantTitle: "ZenitDeck: Testnachricht", wantBody: []string{"„Ops“"}},
		{name: "unit and control characters", status: MsgFiring, mut: func(d *TemplateData) {
			d.Unit = "evil\x1b[31m.service"
			d.Server = "a\nb"
		}, wantTitle: "[Kritisch] CPU hoch – a b", wantBody: []string{"Unit: evil[31m.service"}, notBody: []string{"\x1b"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := base
			d.Status = tc.status
			if tc.mut != nil {
				tc.mut(&d)
			}
			m, err := tmpl.render(d)
			if err != nil {
				t.Fatal(err)
			}
			if m.Title != tc.wantTitle {
				t.Errorf("title = %q, want %q", m.Title, tc.wantTitle)
			}
			for _, w := range tc.wantBody {
				if !strings.Contains(m.Body, w) {
					t.Errorf("body misses %q:\n%s", w, m.Body)
				}
			}
			for _, w := range tc.notBody {
				if strings.Contains(m.Body, w) {
					t.Errorf("body contains %q:\n%s", w, m.Body)
				}
			}
		})
	}
}

func TestRenderTruncates(t *testing.T) {
	tmpl, err := Templates{FiringTitle: "{{.Rule}}", FiringBody: "{{.Description}}"}.compile()
	if err != nil {
		t.Fatal(err)
	}
	m, err := tmpl.render(TemplateData{Status: MsgFiring, Rule: strings.Repeat("ä", 500), Description: strings.Repeat("x", 10000)})
	if err != nil {
		t.Fatal(err)
	}
	if n := len([]rune(m.Title)); n != maxTitleRunes {
		t.Errorf("title runes = %d", n)
	}
	if n := len([]rune(m.Body)); n != maxBodyRunes {
		t.Errorf("body runes = %d", n)
	}
}

func TestFormatting(t *testing.T) {
	tests := []struct {
		got, want string
	}{
		{formatMetricValue(MetricCPU, 93.44), "93,4 %"},
		{formatMetricValue(MetricCPU, 90), "90 %"},
		{formatMetricValue(MetricLoad1PerCPU, 1.256), "1,26"},
		{formatMetricValue(MetricNetRx, 1_234_567), "1,2 MB/s"},
		{formatMetricValue(MetricNetTx, 999), "999 B/s"},
		{formatDuration(45 * time.Second), "45 s"},
		{formatDuration(65 * time.Minute), "1 h 5 min"},
		{formatDuration(49 * time.Hour), "2 d 1 h"},
		{describeCondition(Condition{Metric: &MetricCondition{Metric: MetricDiskUsedPercent, Operator: OpGT, Threshold: 90, ForSeconds: 300}}),
			"Speicherplatz belegt > 90 % (beliebiges Dateisystem) für 5 min"},
		{describeCondition(Condition{Offline: &OfflineCondition{ForSeconds: 120}}), "Server offline seit mindestens 2 min"},
		{describeCondition(Condition{UnitFailed: &UnitFailedCondition{Patterns: []string{"a", "b"}}}), "systemd-Unit fehlgeschlagen (a, b)"},
		{formatTime(time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC), DefaultConfig().location()), "07.12.2026 13:00:00 CET"},
	}
	for i, tc := range tests {
		if tc.got != tc.want {
			t.Errorf("case %d: got %q, want %q", i, tc.got, tc.want)
		}
	}
}
