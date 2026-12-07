package alerts

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"text/template"
	"time"
	"unicode"
	"unicode/utf8"
)

// Templates are text/template sources for notification messages. Empty
// fields use the German defaults. Templates are rendered as plain text for
// every channel (no HTML, Markdown or Telegram parse mode).
//
// Available data (TemplateData): .Status (firing, resolved, repeat, test),
// .StatusText, .Rule, .Description, .Severity, .SeverityText, .Server,
// .ServerID, .Condition, .Metric, .Value, .Threshold, .Mountpoint, .Unit,
// .Details (map), .StartedAt, .ResolvedAt, .Duration, .Link, .Channel.
//
// Security messages (status "security", account lockout) get .Rule
// ("Kontosperre"), .Severity, .StartedAt (time of the lockout), .Link and
// .Details with the keys username, ip, stage, failed_logins and
// locked_until.
type Templates struct {
	FiringTitle   string `json:"firing_title,omitempty"`
	FiringBody    string `json:"firing_body,omitempty"`
	ResolvedTitle string `json:"resolved_title,omitempty"`
	ResolvedBody  string `json:"resolved_body,omitempty"`
	TestTitle     string `json:"test_title,omitempty"`
	TestBody      string `json:"test_body,omitempty"`
	SecurityTitle string `json:"security_title,omitempty"`
	SecurityBody  string `json:"security_body,omitempty"`
}

// German default templates.
const (
	defaultFiringTitle = `[{{.SeverityText}}] {{.Rule}} – {{.Server}}`
	defaultFiringBody  = `{{if eq .Status "repeat"}}Alarm besteht weiterhin{{else}}Alarm ausgelöst{{end}}: {{.Rule}}
Server: {{.Server}}
Bedingung: {{.Condition}}
{{- if .Value}}
Aktueller Wert: {{.Value}}{{end}}
{{- if .Mountpoint}}
Dateisystem: {{.Mountpoint}}{{end}}
{{- if .Unit}}
Unit: {{.Unit}}{{end}}
Schweregrad: {{.SeverityText}}
Seit: {{.StartedAt}}
{{- if .Description}}

{{.Description}}{{end}}
{{- if .Link}}

{{.Link}}{{end}}`
	defaultResolvedTitle = `[Behoben] {{.Rule}} – {{.Server}}`
	defaultResolvedBody  = `Alarm behoben: {{.Rule}}
Server: {{.Server}}
Bedingung: {{.Condition}}
{{- if .Mountpoint}}
Dateisystem: {{.Mountpoint}}{{end}}
{{- if .Unit}}
Unit: {{.Unit}}{{end}}
Ausgelöst: {{.StartedAt}}
Behoben: {{.ResolvedAt}} (Dauer {{.Duration}})
{{- if .Link}}

{{.Link}}{{end}}`
	defaultTestTitle = `ZenitDeck: Testnachricht`
	defaultTestBody  = `Dies ist eine Testnachricht für den Benachrichtigungskanal „{{.Channel}}“.
Wenn sie angekommen ist, ist der Kanal richtig eingerichtet.
{{- if .Link}}

{{.Link}}{{end}}`
	defaultSecurityTitle = `[Sicherheit] Konto „{{index .Details "username"}}“ gesperrt`
	defaultSecurityBody  = `Das Konto „{{index .Details "username"}}“ wurde nach {{index .Details "failed_logins"}} fehlgeschlagenen Anmeldeversuchen gesperrt.
Letzter Versuch: {{.StartedAt}} von {{index .Details "ip"}} ({{index .Details "stage"}})
Gesperrt bis: {{index .Details "locked_until"}}

Wenn die Versuche nicht vom Kontoinhaber stammen, die Quelle prüfen und das Passwort ändern lassen.
{{- if .Link}}

{{.Link}}{{end}}`
)

// Limits of rendered messages (Telegram allows 4096 characters, Discord embed
// titles 256 and descriptions 4096).
const (
	maxTitleRunes = 200
	maxBodyRunes  = 3500
)

// Message kinds.
const (
	MsgFiring   = "firing"
	MsgRepeat   = "repeat"
	MsgResolved = "resolved"
	MsgTest     = "test"
	MsgSecurity = "security"
)

// TemplateData is the data available to templates. All strings are already
// formatted for display.
type TemplateData struct {
	Status       string
	StatusText   string
	Rule         string
	Description  string
	Severity     string
	SeverityText string
	Server       string
	ServerID     string
	Condition    string
	Metric       string
	Value        string
	Threshold    string
	Mountpoint   string
	Unit         string
	Details      map[string]string
	StartedAt    string
	ResolvedAt   string
	Duration     string
	Link         string
	Channel      string
}

// Message is a rendered notification.
type Message struct {
	Kind     string
	Title    string
	Body     string
	Severity string
	Link     string
	Time     time.Time
}

type compiledTemplates struct {
	firingTitle, firingBody, resolvedTitle, resolvedBody, testTitle, testBody *template.Template
	securityTitle, securityBody                                               *template.Template
}

func (t Templates) compile() (*compiledTemplates, error) {
	parse := func(name, src, def string) (*template.Template, error) {
		if src == "" {
			src = def
		}
		tt, err := template.New(name).Option("missingkey=zero").Parse(src)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		return tt, nil
	}
	var c compiledTemplates
	var err error
	for _, x := range []struct {
		dst       **template.Template
		name, src string
		def       string
	}{
		{&c.firingTitle, "firing_title", t.FiringTitle, defaultFiringTitle},
		{&c.firingBody, "firing_body", t.FiringBody, defaultFiringBody},
		{&c.resolvedTitle, "resolved_title", t.ResolvedTitle, defaultResolvedTitle},
		{&c.resolvedBody, "resolved_body", t.ResolvedBody, defaultResolvedBody},
		{&c.testTitle, "test_title", t.TestTitle, defaultTestTitle},
		{&c.testBody, "test_body", t.TestBody, defaultTestBody},
		{&c.securityTitle, "security_title", t.SecurityTitle, defaultSecurityTitle},
		{&c.securityBody, "security_body", t.SecurityBody, defaultSecurityBody},
	} {
		if *x.dst, err = parse(x.name, x.src, x.def); err != nil {
			return nil, err
		}
	}
	// Render once with sample data so that runtime errors (e.g. calling a
	// missing method) show up at startup.
	for _, d := range []TemplateData{sampleData(), sampleSecurityData()} {
		if _, err := c.render(d); err != nil {
			return nil, err
		}
	}
	return &c, nil
}

func (c *compiledTemplates) render(d TemplateData) (Message, error) {
	title, body := c.firingTitle, c.firingBody
	switch d.Status {
	case MsgResolved:
		title, body = c.resolvedTitle, c.resolvedBody
	case MsgTest:
		title, body = c.testTitle, c.testBody
	case MsgSecurity:
		title, body = c.securityTitle, c.securityBody
	}
	var tb, bb bytes.Buffer
	if err := title.Execute(&tb, d); err != nil {
		return Message{}, err
	}
	if err := body.Execute(&bb, d); err != nil {
		return Message{}, err
	}
	return Message{
		Kind:     d.Status,
		Title:    truncateRunes(sanitize(tb.String(), false), maxTitleRunes),
		Body:     truncateRunes(sanitize(strings.TrimSpace(bb.String()), true), maxBodyRunes),
		Severity: d.Severity,
		Link:     d.Link,
	}, nil
}

func sampleData() TemplateData {
	return TemplateData{Status: MsgFiring, StatusText: "Ausgelöst", Rule: "Regel", Severity: SeverityWarning,
		SeverityText: "Warnung", Server: "server", ServerID: "00000000-0000-0000-0000-000000000000",
		Condition: "CPU > 90 %", Metric: "CPU", Value: "95 %", Threshold: "90 %", Details: map[string]string{},
		StartedAt: "01.01.2026 00:00:00 MEZ", Link: "https://example.org", Channel: "Kanal"}
}

func sampleSecurityData() TemplateData {
	return TemplateData{Status: MsgSecurity, StatusText: "Sicherheit", Rule: "Kontosperre", Severity: SeverityCritical,
		SeverityText: "Kritisch", StartedAt: "01.01.2026 00:00:00 MEZ", Link: "https://example.org", Channel: "Kanal",
		Details: map[string]string{"username": "admin", "ip": "192.0.2.1", "stage": "Passwort", "failed_logins": "5",
			"locked_until": "01.01.2026 00:01:00 MEZ"}}
}

// sanitize removes control characters (keeps newlines and tabs if multiline)
// and invalid UTF-8.
func sanitize(s string, multiline bool) string {
	s = strings.ToValidUTF8(s, "�")
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			if multiline {
				return r
			}
			return ' '
		}
		if r == '\r' {
			return -1
		}
		if unicode.IsControl(r) || r == ' ' || r == ' ' {
			return -1
		}
		return r
	}, s)
}

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

// ---------------------------------------------------------------- formatting (German)

var severityText = map[string]string{
	SeverityInfo:     "Info",
	SeverityWarning:  "Warnung",
	SeverityCritical: "Kritisch",
}

var statusText = map[string]string{
	MsgFiring:   "Ausgelöst",
	MsgRepeat:   "Besteht weiterhin",
	MsgResolved: "Behoben",
	MsgTest:     "Test",
}

var metricText = map[string]string{
	MetricCPU:             "CPU-Auslastung",
	MetricMemUsedPercent:  "Arbeitsspeicher belegt",
	MetricDiskUsedPercent: "Speicherplatz belegt",
	MetricLoad1PerCPU:     "Load (1 min) pro CPU",
	MetricSwapUsedPercent: "Swap belegt",
	MetricNetRx:           "Netzwerk empfangen",
	MetricNetTx:           "Netzwerk gesendet",
}

// formatNumber formats with a German decimal comma and up to prec decimals.
func formatNumber(v float64, prec int) string {
	s := strconv.FormatFloat(v, 'f', prec, 64)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return strings.Replace(s, ".", ",", 1)
}

// formatMetricValue formats a value of the metric for display.
func formatMetricValue(metric string, v float64) string {
	switch {
	case isPercentMetric(metric):
		return formatNumber(v, 1) + " %"
	case metric == MetricLoad1PerCPU:
		return formatNumber(v, 2)
	case metric == MetricNetRx, metric == MetricNetTx:
		return formatRate(v)
	}
	return formatNumber(v, 2)
}

func formatRate(v float64) string {
	units := []string{"B/s", "kB/s", "MB/s", "GB/s", "TB/s"}
	i := 0
	for v >= 1000 && i < len(units)-1 {
		v /= 1000
		i++
	}
	return formatNumber(v, 1) + " " + units[i]
}

// formatDuration formats d in German ("1 h 5 min", "45 s").
func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%d s", int(d.Round(time.Second)/time.Second))
	}
	d = d.Round(time.Minute)
	days := d / (24 * time.Hour)
	d -= days * 24 * time.Hour
	h := d / time.Hour
	d -= h * time.Hour
	m := d / time.Minute
	var parts []string
	if days > 0 {
		parts = append(parts, fmt.Sprintf("%d d", days))
	}
	if h > 0 {
		parts = append(parts, fmt.Sprintf("%d h", h))
	}
	if m > 0 {
		parts = append(parts, fmt.Sprintf("%d min", m))
	}
	return strings.Join(parts, " ")
}

// describeCondition returns a German description of the condition.
func describeCondition(c Condition) string {
	switch {
	case c.Metric != nil:
		m := c.Metric
		s := fmt.Sprintf("%s %s %s", metricText[m.Metric], m.Operator, formatMetricValue(m.Metric, m.Threshold))
		if m.Metric == MetricDiskUsedPercent {
			if m.Mountpoint != "" {
				s += " (" + m.Mountpoint + ")"
			} else {
				s += " (beliebiges Dateisystem)"
			}
		}
		if m.ForSeconds > 0 {
			s += " für " + formatDuration(time.Duration(m.ForSeconds)*time.Second)
		}
		return s
	case c.Offline != nil:
		if c.Offline.ForSeconds > 0 {
			return "Server offline seit mindestens " + formatDuration(time.Duration(c.Offline.ForSeconds)*time.Second)
		}
		return "Server offline"
	case c.UnitFailed != nil:
		return "systemd-Unit fehlgeschlagen (" + strings.Join(c.UnitFailed.Patterns, ", ") + ")"
	case c.AgentEvent != nil:
		return "Agent-Ereignis „" + c.AgentEvent.Kind + "“"
	}
	return ""
}

// formatTime formats t in loc, e.g. "07.12.2026 14:03:00 MEZ".
func formatTime(t time.Time, loc *time.Location) string {
	if t.IsZero() {
		return ""
	}
	return t.In(loc).Format("02.01.2006 15:04:05 MST")
}
