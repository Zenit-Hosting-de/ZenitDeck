package alerts

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func validRuleProto() *apiv1.AlertRule {
	return &apiv1.AlertRule{
		Name:     "Disk voll",
		Scope:    &apiv1.AlertScope{Selector: &apiv1.AlertScope_AllServers{AllServers: true}},
		Severity: apiv1.AlertSeverity_ALERT_SEVERITY_CRITICAL,
		Condition: &apiv1.AlertCondition{Kind: &apiv1.AlertCondition_Metric{Metric: &apiv1.AlertMetricThreshold{
			Metric: apiv1.AlertMetric_ALERT_METRIC_DISK_USED_PERCENT, Operator: apiv1.AlertOperator_ALERT_OPERATOR_GT, Threshold: 90,
		}}},
		Enabled: true,
	}
}

func TestRuleFromProto(t *testing.T) {
	cfg := DefaultConfig()
	metric := func(m *apiv1.AlertMetricThreshold) *apiv1.AlertCondition {
		return &apiv1.AlertCondition{Kind: &apiv1.AlertCondition_Metric{Metric: m}}
	}
	tests := []struct {
		name    string
		mutate  func(r *apiv1.AlertRule)
		wantErr string
		check   func(t *testing.T, r Rule)
	}{
		{name: "valid", check: func(t *testing.T, r Rule) {
			if r.Condition.Kind() != KindMetric || r.Severity != SeverityCritical || !r.Scope.All {
				t.Errorf("rule = %+v", r)
			}
		}},
		{name: "nil", mutate: nil, wantErr: "rule is required"},
		{name: "empty name", mutate: func(r *apiv1.AlertRule) { r.Name = "  " }, wantErr: "name is required"},
		{name: "control chars in name", mutate: func(r *apiv1.AlertRule) { r.Name = "a\nb" }, wantErr: "control characters"},
		{name: "long name", mutate: func(r *apiv1.AlertRule) { r.Name = strings.Repeat("x", 101) }, wantErr: "at most 100"},
		{name: "multiline description ok", mutate: func(r *apiv1.AlertRule) { r.Description = "a\nb" }},
		{name: "no scope", mutate: func(r *apiv1.AlertRule) { r.Scope = nil }, wantErr: "scope is required"},
		{name: "all false", mutate: func(r *apiv1.AlertRule) {
			r.Scope = &apiv1.AlertScope{Selector: &apiv1.AlertScope_AllServers{AllServers: false}}
		}, wantErr: "all_servers must be true"},
		{name: "labels", mutate: func(r *apiv1.AlertRule) {
			r.Scope = &apiv1.AlertScope{Selector: &apiv1.AlertScope_Labels{Labels: &apiv1.AlertLabelSelector{Match: map[string]string{"env": "prod"}}}}
		}, check: func(t *testing.T, r Rule) {
			if r.Scope.Labels["env"] != "prod" {
				t.Errorf("scope = %+v", r.Scope)
			}
		}},
		{name: "empty labels", mutate: func(r *apiv1.AlertRule) {
			r.Scope = &apiv1.AlertScope{Selector: &apiv1.AlertScope_Labels{Labels: &apiv1.AlertLabelSelector{}}}
		}, wantErr: "at least one label"},
		{name: "invalid label key", mutate: func(r *apiv1.AlertRule) {
			r.Scope = &apiv1.AlertScope{Selector: &apiv1.AlertScope_Labels{Labels: &apiv1.AlertLabelSelector{Match: map[string]string{"bad key!": "x"}}}}
		}, wantErr: "invalid label key"},
		{name: "server ids deduplicated", mutate: func(r *apiv1.AlertRule) {
			id := uuid.NewString()
			r.Scope = &apiv1.AlertScope{Selector: &apiv1.AlertScope_ServerIds{ServerIds: &apiv1.AlertServerIDs{Ids: []string{id, id}}}}
		}, check: func(t *testing.T, r Rule) {
			if len(r.Scope.ServerIDs) != 1 {
				t.Errorf("server ids = %v", r.Scope.ServerIDs)
			}
		}},
		{name: "invalid server id", mutate: func(r *apiv1.AlertRule) {
			r.Scope = &apiv1.AlertScope{Selector: &apiv1.AlertScope_ServerIds{ServerIds: &apiv1.AlertServerIDs{Ids: []string{"x"}}}}
		}, wantErr: "invalid server id"},
		{name: "cluster with roles normalized", mutate: func(r *apiv1.AlertRule) {
			r.Scope = &apiv1.AlertScope{Selector: &apiv1.AlertScope_Cluster{Cluster: &apiv1.AlertClusterSelector{
				ClusterId: "6f1c2a4e-1111-4222-8333-944455556666", Roles: []string{"web", "db", "web"}}}}
		}, check: func(t *testing.T, r Rule) {
			if c := r.Scope.Cluster; c == nil || c.ID.String() != "6f1c2a4e-1111-4222-8333-944455556666" || !slices.Equal(c.Roles, []string{"db", "web"}) {
				t.Errorf("scope = %+v", r.Scope)
			}
		}},
		{name: "cluster without roles", mutate: func(r *apiv1.AlertRule) {
			r.Scope = &apiv1.AlertScope{Selector: &apiv1.AlertScope_Cluster{Cluster: &apiv1.AlertClusterSelector{ClusterId: uuid.NewString()}}}
		}, check: func(t *testing.T, r Rule) {
			if c := r.Scope.Cluster; c == nil || c.Roles != nil {
				t.Errorf("scope = %+v", r.Scope)
			}
		}},
		{name: "cluster invalid id", mutate: func(r *apiv1.AlertRule) {
			r.Scope = &apiv1.AlertScope{Selector: &apiv1.AlertScope_Cluster{Cluster: &apiv1.AlertClusterSelector{ClusterId: "web"}}}
		}, wantErr: "cluster_id must be a UUID"},
		{name: "cluster invalid role", mutate: func(r *apiv1.AlertRule) {
			r.Scope = &apiv1.AlertScope{Selector: &apiv1.AlertScope_Cluster{Cluster: &apiv1.AlertClusterSelector{
				ClusterId: uuid.NewString(), Roles: []string{"Bad Role"}}}}
		}, wantErr: "scope.cluster.roles"},
		{name: "no severity", mutate: func(r *apiv1.AlertRule) { r.Severity = 0 }, wantErr: "severity is required"},
		{name: "no condition", mutate: func(r *apiv1.AlertRule) { r.Condition = nil }, wantErr: "condition is required"},
		{name: "no metric", mutate: func(r *apiv1.AlertRule) {
			r.Condition = metric(&apiv1.AlertMetricThreshold{Operator: apiv1.AlertOperator_ALERT_OPERATOR_GT})
		}, wantErr: "metric is required"},
		{name: "no operator", mutate: func(r *apiv1.AlertRule) {
			r.Condition = metric(&apiv1.AlertMetricThreshold{Metric: apiv1.AlertMetric_ALERT_METRIC_CPU})
		}, wantErr: "operator is required"},
		{name: "percent above 100", mutate: func(r *apiv1.AlertRule) {
			r.Condition = metric(&apiv1.AlertMetricThreshold{Metric: apiv1.AlertMetric_ALERT_METRIC_CPU, Operator: apiv1.AlertOperator_ALERT_OPERATOR_GT, Threshold: 101})
		}, wantErr: "between 0 and 100"},
		{name: "negative threshold", mutate: func(r *apiv1.AlertRule) {
			r.Condition = metric(&apiv1.AlertMetricThreshold{Metric: apiv1.AlertMetric_ALERT_METRIC_NET_RX, Operator: apiv1.AlertOperator_ALERT_OPERATOR_GT, Threshold: -1})
		}, wantErr: "non-negative"},
		{name: "net threshold above 100 ok", mutate: func(r *apiv1.AlertRule) {
			r.Condition = metric(&apiv1.AlertMetricThreshold{Metric: apiv1.AlertMetric_ALERT_METRIC_NET_RX, Operator: apiv1.AlertOperator_ALERT_OPERATOR_GT, Threshold: 1e9})
		}},
		{name: "for too long", mutate: func(r *apiv1.AlertRule) {
			r.Condition = metric(&apiv1.AlertMetricThreshold{Metric: apiv1.AlertMetric_ALERT_METRIC_CPU, Operator: apiv1.AlertOperator_ALERT_OPERATOR_GT, Threshold: 90, ForSeconds: 86401})
		}, wantErr: "for_seconds must be at most"},
		{name: "mountpoint", mutate: func(r *apiv1.AlertRule) { r.GetCondition().GetMetric().Mountpoint = "/var/lib" }},
		{name: "relative mountpoint", mutate: func(r *apiv1.AlertRule) { r.GetCondition().GetMetric().Mountpoint = "var" }, wantErr: "clean absolute path"},
		{name: "unclean mountpoint", mutate: func(r *apiv1.AlertRule) { r.GetCondition().GetMetric().Mountpoint = "/var/../etc" }, wantErr: "clean absolute path"},
		{name: "mountpoint for cpu", mutate: func(r *apiv1.AlertRule) {
			r.Condition = metric(&apiv1.AlertMetricThreshold{Metric: apiv1.AlertMetric_ALERT_METRIC_CPU, Operator: apiv1.AlertOperator_ALERT_OPERATOR_GT, Threshold: 9, Mountpoint: "/"})
		}, wantErr: "only allowed for disk"},
		{name: "offline", mutate: func(r *apiv1.AlertRule) {
			r.Condition = &apiv1.AlertCondition{Kind: &apiv1.AlertCondition_ServerOffline{ServerOffline: &apiv1.AlertServerOffline{ForSeconds: 300}}}
		}, check: func(t *testing.T, r Rule) {
			if r.Condition.ForDuration() != 5*time.Minute {
				t.Errorf("for = %v", r.Condition.ForDuration())
			}
		}},
		{name: "unit patterns", mutate: func(r *apiv1.AlertRule) {
			r.Condition = &apiv1.AlertCondition{Kind: &apiv1.AlertCondition_UnitFailed{UnitFailed: &apiv1.AlertUnitFailed{UnitPatterns: []string{"nginx.service", "*.service", "nginx.service"}}}}
		}, check: func(t *testing.T, r Rule) {
			if len(r.Condition.UnitFailed.Patterns) != 2 {
				t.Errorf("patterns = %v", r.Condition.UnitFailed.Patterns)
			}
		}},
		{name: "no unit patterns", mutate: func(r *apiv1.AlertRule) {
			r.Condition = &apiv1.AlertCondition{Kind: &apiv1.AlertCondition_UnitFailed{UnitFailed: &apiv1.AlertUnitFailed{}}}
		}, wantErr: "unit_patterns must contain"},
		{name: "bad unit pattern chars", mutate: func(r *apiv1.AlertRule) {
			r.Condition = &apiv1.AlertCondition{Kind: &apiv1.AlertCondition_UnitFailed{UnitFailed: &apiv1.AlertUnitFailed{UnitPatterns: []string{"a b"}}}}
		}, wantErr: "invalid unit pattern"},
		{name: "malformed glob", mutate: func(r *apiv1.AlertRule) {
			r.Condition = &apiv1.AlertCondition{Kind: &apiv1.AlertCondition_UnitFailed{UnitFailed: &apiv1.AlertUnitFailed{UnitPatterns: []string{"[a"}}}}
		}, wantErr: "invalid unit pattern"},
		{name: "auto resolve too short", mutate: func(r *apiv1.AlertRule) {
			r.Condition = &apiv1.AlertCondition{Kind: &apiv1.AlertCondition_UnitFailed{UnitFailed: &apiv1.AlertUnitFailed{UnitPatterns: []string{"x"}, AutoResolveSeconds: 10}}}
		}, wantErr: "auto_resolve_seconds"},
		{name: "agent event", mutate: func(r *apiv1.AlertRule) {
			r.Condition = &apiv1.AlertCondition{Kind: &apiv1.AlertCondition_AgentEvent{AgentEvent: &apiv1.AlertAgentEvent{Kind: "metrics_dropped"}}}
		}},
		{name: "bad agent event kind", mutate: func(r *apiv1.AlertRule) {
			r.Condition = &apiv1.AlertCondition{Kind: &apiv1.AlertCondition_AgentEvent{AgentEvent: &apiv1.AlertAgentEvent{Kind: "Bad Kind"}}}
		}, wantErr: "kind must match"},
		{name: "too many channels", mutate: func(r *apiv1.AlertRule) {
			for range 11 {
				r.ChannelIds = append(r.ChannelIds, uuid.NewString())
			}
		}, wantErr: "at most 10 channels"},
		{name: "invalid channel id", mutate: func(r *apiv1.AlertRule) { r.ChannelIds = []string{"nope"} }, wantErr: "invalid channel id"},
		{name: "repeat too short", mutate: func(r *apiv1.AlertRule) { r.RepeatIntervalSeconds = 60 }, wantErr: "repeat_interval_seconds"},
		{name: "repeat ok", mutate: func(r *apiv1.AlertRule) { r.RepeatIntervalSeconds = 3600 }, check: func(t *testing.T, r Rule) {
			if r.RepeatInterval != time.Hour {
				t.Errorf("repeat = %v", r.RepeatInterval)
			}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var pb *apiv1.AlertRule
			if tc.name != "nil" {
				pb = validRuleProto()
				if tc.mutate != nil {
					tc.mutate(pb)
				}
			}
			r, err := RuleFromProto(pb, cfg)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.check != nil {
				tc.check(t, r)
			}
			// Round trip through the API representation.
			back, err := RuleFromProto(r.Proto(), cfg)
			if err != nil {
				t.Fatalf("round trip: %v", err)
			}
			if back.Condition.Kind() != r.Condition.Kind() || back.Name != r.Name {
				t.Errorf("round trip = %+v", back)
			}
		})
	}
}

func TestChannelFromProto(t *testing.T) {
	cfg := DefaultConfig()
	smtpCh := func(mut func(*apiv1.AlertSmtpConfig)) *apiv1.AlertChannel {
		c := &apiv1.AlertSmtpConfig{Host: "mail.example.org", Security: apiv1.AlertSmtpSecurity_ALERT_SMTP_SECURITY_STARTTLS,
			Username: "alerts", Password: "pw", From: "ZenitDeck <deck@example.org>", To: []string{"ops@example.org"}}
		if mut != nil {
			mut(c)
		}
		return &apiv1.AlertChannel{Name: "Mail", Enabled: true, Config: &apiv1.AlertChannel_Smtp{Smtp: c}}
	}
	discord := func(u string) *apiv1.AlertChannel {
		return &apiv1.AlertChannel{Name: "Discord", Config: &apiv1.AlertChannel_Discord{Discord: &apiv1.AlertDiscordConfig{WebhookUrl: u}}}
	}
	telegram := func(token, chat string) *apiv1.AlertChannel {
		return &apiv1.AlertChannel{Name: "TG", Config: &apiv1.AlertChannel_Telegram{Telegram: &apiv1.AlertTelegramConfig{BotToken: token, ChatId: chat}}}
	}
	const token = "123456:ABCdefGHIjklMNOpqrSTUvwxYZ012345678"
	tests := []struct {
		name       string
		in         *apiv1.AlertChannel
		create     bool
		wantErr    string
		wantSecret string
		check      func(t *testing.T, c Channel)
	}{
		{name: "smtp", in: smtpCh(nil), create: true, wantSecret: "pw", check: func(t *testing.T, c Channel) {
			if c.SMTP.Port != 587 || c.SMTP.Security != SMTPStartTLS || c.SMTP.From != `"ZenitDeck" <deck@example.org>` {
				t.Errorf("smtp = %+v", c.SMTP)
			}
		}},
		{name: "smtp tls default port", in: smtpCh(func(c *apiv1.AlertSmtpConfig) { c.Security = apiv1.AlertSmtpSecurity_ALERT_SMTP_SECURITY_TLS }),
			create: true, wantSecret: "pw", check: func(t *testing.T, c Channel) {
				if c.SMTP.Port != 465 {
					t.Errorf("port = %d", c.SMTP.Port)
				}
			}},
		{name: "smtp ip host", in: smtpCh(func(c *apiv1.AlertSmtpConfig) { c.Host = "10.0.0.5"; c.Port = 2525 }), create: true, wantSecret: "pw"},
		{name: "smtp bad host", in: smtpCh(func(c *apiv1.AlertSmtpConfig) { c.Host = "mail example" }), wantErr: "smtp.host"},
		{name: "smtp host with scheme", in: smtpCh(func(c *apiv1.AlertSmtpConfig) { c.Host = "smtp://mail" }), wantErr: "smtp.host"},
		{name: "smtp no security", in: smtpCh(func(c *apiv1.AlertSmtpConfig) { c.Security = 0 }), wantErr: "smtp.security"},
		{name: "smtp port", in: smtpCh(func(c *apiv1.AlertSmtpConfig) { c.Port = 70000 }), wantErr: "smtp.port"},
		{name: "smtp header injection in from", in: smtpCh(func(c *apiv1.AlertSmtpConfig) { c.From = "a@b.c\r\nBcc: x@y.z" }), wantErr: "smtp.from"},
		{name: "smtp no recipients", in: smtpCh(func(c *apiv1.AlertSmtpConfig) { c.To = nil }), wantErr: "smtp.to"},
		{name: "smtp bad recipient", in: smtpCh(func(c *apiv1.AlertSmtpConfig) { c.To = []string{"nope"} }), wantErr: "smtp.to"},
		{name: "smtp password required with username", in: smtpCh(func(c *apiv1.AlertSmtpConfig) { c.Password = "" }), create: true, wantErr: "password is required"},
		{name: "smtp update keeps password", in: smtpCh(func(c *apiv1.AlertSmtpConfig) { c.Password = "" }), create: false},
		{name: "smtp without auth", in: smtpCh(func(c *apiv1.AlertSmtpConfig) { c.Username = ""; c.Password = "" }), create: true},
		{name: "discord", in: discord("https://discord.com/api/webhooks/123/abc_DEF-1"), create: true, wantSecret: "https://discord.com/api/webhooks/123/abc_DEF-1"},
		{name: "discordapp", in: discord("https://discordapp.com/api/webhooks/123/abc"), create: true, wantSecret: "https://discordapp.com/api/webhooks/123/abc"},
		{name: "discord http", in: discord("http://discord.com/api/webhooks/123/abc"), wantErr: "https"},
		{name: "discord other host", in: discord("https://evil.example/api/webhooks/123/abc"), wantErr: "host must be one of"},
		{name: "discord lookalike host", in: discord("https://discord.com.evil.example/api/webhooks/123/abc"), wantErr: "host must be one of"},
		{name: "discord userinfo", in: discord("https://x@discord.com/api/webhooks/123/abc"), wantErr: "credentials"},
		{name: "discord query", in: discord("https://discord.com/api/webhooks/123/abc?x=1"), wantErr: "query"},
		{name: "discord path", in: discord("https://discord.com/api/other/123/abc"), wantErr: "must look like"},
		{name: "discord traversal", in: discord("https://discord.com/api/webhooks/123/../../x"), wantErr: "must look like"},
		{name: "discord missing on create", in: discord(""), create: true, wantErr: "webhook_url is required"},
		{name: "discord keep on update", in: discord(""), create: false},
		{name: "telegram", in: telegram(token, "-1001234567"), create: true, wantSecret: token},
		{name: "telegram channel name", in: telegram(token, "@zenit_alerts"), create: true, wantSecret: token},
		{name: "telegram bad chat", in: telegram(token, "abc"), wantErr: "chat_id"},
		{name: "telegram bad token", in: telegram("123/../x", "1"), wantErr: "bot_token"},
		{name: "telegram missing token", in: telegram("", "1"), create: true, wantErr: "bot_token is required"},
		{name: "no config", in: &apiv1.AlertChannel{Name: "x"}, wantErr: "channel config"},
		{name: "no name", in: &apiv1.AlertChannel{Config: &apiv1.AlertChannel_Discord{Discord: &apiv1.AlertDiscordConfig{}}}, wantErr: "name is required"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, secret, err := ChannelFromProto(tc.in, cfg, tc.create)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if secret != tc.wantSecret {
				t.Errorf("secret = %q, want %q", secret, tc.wantSecret)
			}
			if tc.check != nil {
				tc.check(t, c)
			}
			// The API representation never contains secrets.
			c.HasSecret = secret != ""
			pb := c.Proto()
			if pb.GetSmtp().GetPassword() != "" || pb.GetDiscord().GetWebhookUrl() != "" || pb.GetTelegram().GetBotToken() != "" {
				t.Error("secret in API representation")
			}
			if strings.Contains(c.String(), "pw") && secret == "pw" {
				t.Error("String leaks secret")
			}
		})
	}
}

func TestScopeMatches(t *testing.T) {
	id, other, cl, cl2 := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	member := Memberships{cl: {"db", "web"}, cl2: nil}
	tests := []struct {
		name     string
		scope    Scope
		id       uuid.UUID
		labels   map[string]string
		clusters Memberships
		want     bool
	}{
		{"cluster member", Scope{Cluster: &ClusterScope{ID: cl}}, id, nil, member, true},
		{"cluster member without roles", Scope{Cluster: &ClusterScope{ID: cl2}}, id, nil, member, true},
		{"cluster role match", Scope{Cluster: &ClusterScope{ID: cl, Roles: []string{"lb", "web"}}}, id, nil, member, true},
		{"cluster role miss", Scope{Cluster: &ClusterScope{ID: cl, Roles: []string{"lb"}}}, id, nil, member, false},
		{"cluster role on member without roles", Scope{Cluster: &ClusterScope{ID: cl2, Roles: []string{"web"}}}, id, nil, member, false},
		{"not a member", Scope{Cluster: &ClusterScope{ID: uuid.New()}}, id, nil, member, false},
		{"no memberships", Scope{Cluster: &ClusterScope{ID: cl}}, id, nil, nil, false},
		{"all", Scope{All: true}, id, nil, nil, true},
		{"labels match", Scope{Labels: map[string]string{"env": "prod"}}, id, map[string]string{"env": "prod", "x": "y"}, nil, true},
		{"labels value differs", Scope{Labels: map[string]string{"env": "prod"}}, id, map[string]string{"env": "dev"}, nil, false},
		{"labels missing", Scope{Labels: map[string]string{"env": "prod", "role": "db"}}, id, map[string]string{"env": "prod"}, nil, false},
		{"ids", Scope{ServerIDs: []uuid.UUID{other, id}}, id, nil, nil, true},
		{"ids miss", Scope{ServerIDs: []uuid.UUID{other}}, id, nil, nil, false},
		{"empty", Scope{}, id, nil, nil, false},
	}
	for _, tc := range tests {
		if got := tc.scope.Matches(tc.id, tc.labels, tc.clusters); got != tc.want {
			t.Errorf("%s: got %v", tc.name, got)
		}
	}
}

func TestCompareAndUnitMatch(t *testing.T) {
	tests := []struct {
		op   string
		v    float64
		want bool
	}{
		{OpGT, 90, false}, {OpGT, 90.1, true}, {OpGTE, 90, true}, {OpLT, 89, true}, {OpLTE, 90, true}, {OpLTE, 91, false}, {"?", 1, false},
	}
	for _, tc := range tests {
		if got := (MetricCondition{Operator: tc.op, Threshold: 90}).Compare(tc.v); got != tc.want {
			t.Errorf("%v %s 90 = %v", tc.v, tc.op, got)
		}
	}
	u := UnitFailedCondition{Patterns: []string{"nginx.service", "php*-fpm.service", "app@?.service"}}
	units := []struct {
		unit string
		want bool
	}{
		{"nginx.service", true}, {"php8.2-fpm.service", true}, {"app@1.service", true}, {"app@12.service", false}, {"sshd.service", false},
	}
	for _, tc := range units {
		if got := u.MatchUnit(tc.unit); got != tc.want {
			t.Errorf("MatchUnit(%q) = %v", tc.unit, got)
		}
	}
}

func TestSameSMTPDestination(t *testing.T) {
	base := SMTPSettings{Host: "mail.example.org", Port: 587, Security: SMTPStartTLS, Username: "alerts"}
	tests := []struct {
		name string
		mut  func(*SMTPSettings)
		want bool
	}{
		{name: "unchanged", want: true},
		{name: "host case differs", mut: func(s *SMTPSettings) { s.Host = "Mail.Example.org" }, want: true},
		{name: "recipients changed", mut: func(s *SMTPSettings) { s.To = []string{"x@example.org"} }, want: true},
		{name: "other host", mut: func(s *SMTPSettings) { s.Host = "attacker.example" }},
		{name: "other port", mut: func(s *SMTPSettings) { s.Port = 2525 }},
		{name: "other security", mut: func(s *SMTPSettings) { s.Security = SMTPTLS }},
		{name: "other username", mut: func(s *SMTPSettings) { s.Username = "root" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := base
			if tt.mut != nil {
				tt.mut(&b)
			}
			if got := sameSMTPDestination(&base, &b); got != tt.want {
				t.Fatalf("sameSMTPDestination = %v, want %v", got, tt.want)
			}
		})
	}
	if sameSMTPDestination(nil, &base) {
		t.Fatal("nil settings must not match")
	}
}
