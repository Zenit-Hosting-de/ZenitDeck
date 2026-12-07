package alerts

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/migrations"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// startDB starts TimescaleDB and applies all embedded migrations (00001 ..
// 00006; gaps of migrations other milestones have not added yet are fine).
func startDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test (docker) skipped in -short mode")
	}
	testcontainers.SkipIfProviderIsNotHealthy(t)
	ctx := context.Background()
	ctr, err := postgres.Run(ctx, "timescale/timescaledb:2.17.2-pg16",
		postgres.WithDatabase("zenitdeck"), postgres.WithUsername("zenitdeck"), postgres.WithPassword("zenitdeck"),
		postgres.BasicWaitStrategies(),
	)
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Skipf("database container not available: %v", err)
	}
	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Up(ctx); err != nil {
		t.Fatalf("migrations up: %v", err)
	}
	return pool
}

func TestIntegrationAlerts(t *testing.T) {
	pool := startDB(t)
	ctx := context.Background()
	log := quietLog()
	q := sqlc.New(pool)

	kek, err := crypto.NewKEK(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	sealer := crypto.NewSealer(kek)
	al := audit.New(pool, log)
	hub := NewHub(64)
	watch := hub.Subscribe()
	defer watch.Close()

	userID := uuid.New()
	mustExec(t, pool, `INSERT INTO users (id, username, password_hash, role) VALUES ($1, 'alice', 'x', 'admin')`, userID)
	web, db := uuid.New(), uuid.New()
	mustExec(t, pool, `INSERT INTO servers (id, name, status, inventory, last_seen_at) VALUES ($1, 'web-1', 'online', '{"cpuCount": 4}', now())`, web)
	mustExec(t, pool, `INSERT INTO servers (id, name, status, inventory, last_seen_at) VALUES ($1, 'db-1', 'online', '{}', now())`, db)
	mustExec(t, pool, `INSERT INTO server_labels (server_id, key, value) VALUES ($1, 'env', 'prod')`, web)

	cfg := DefaultConfig()
	sender := &scriptedSender{}
	notifier, err := NewNotifier(cfg, NewDBChannels(q, sealer), log, NotifierOptions{Senders: map[string]Sender{ChannelTelegram: sender}})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(cfg, ServiceDeps{Pool: pool, Sealer: sealer, Audit: al, Hub: hub, Tester: notifier,
		PublicURL: "https://deck.example.org", Log: log})
	if err != nil {
		t.Fatal(err)
	}
	uctx := auth.WithPrincipal(ctx, auth.Principal{UserID: userID, Username: "alice", Role: auth.RoleAdmin, MFA: true, MFAAt: time.Now()})

	// --- channels: secrets are sealed and never returned.
	cr, err := svc.CreateChannel(uctx, connect.NewRequest(&apiv1.CreateAlertChannelRequest{Channel: &apiv1.AlertChannel{
		Name: "Ops Telegram", Enabled: true,
		Config: &apiv1.AlertChannel_Telegram{Telegram: &apiv1.AlertTelegramConfig{BotToken: testToken, ChatId: "-100123"}},
	}}))
	if err != nil {
		t.Fatal(err)
	}
	ch := cr.Msg.GetChannel()
	if ch.GetTelegram().GetBotToken() != "" || !ch.GetTelegram().GetHasBotToken() || ch.GetKind() != apiv1.AlertChannelKind_ALERT_CHANNEL_KIND_TELEGRAM {
		t.Fatalf("channel = %v", ch)
	}
	chID := uuid.MustParse(ch.GetId())
	var stored []byte
	if err := pool.QueryRow(ctx, `SELECT secret_enc FROM alert_channels WHERE id = $1`, chID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(stored, []byte(testToken)) || len(stored) == 0 {
		t.Fatal("secret stored in plain text")
	}
	if _, err := sealer.Open(stored, []byte("alert_channels:secret_enc:"+uuid.NewString())); err == nil {
		t.Fatal("secret opens with the AAD of another row")
	}
	// Update without a token keeps it; changing the kind is refused.
	if _, err := svc.UpdateChannel(uctx, connect.NewRequest(&apiv1.UpdateAlertChannelRequest{Channel: &apiv1.AlertChannel{
		Id: ch.GetId(), Name: "Ops Telegram", Enabled: true,
		Config: &apiv1.AlertChannel_Telegram{Telegram: &apiv1.AlertTelegramConfig{ChatId: "@zenit_ops"}},
	}})); err != nil {
		t.Fatal(err)
	}
	loaded, err := NewDBChannels(q, sealer).LoadChannel(ctx, chID)
	if err != nil || loaded.Secret != testToken || loaded.Telegram.ChatID != "@zenit_ops" {
		t.Fatalf("loaded = %v, %v", loaded, err)
	}
	_, err = svc.UpdateChannel(uctx, connect.NewRequest(&apiv1.UpdateAlertChannelRequest{Channel: &apiv1.AlertChannel{
		Id: ch.GetId(), Name: "Ops Telegram",
		Config: &apiv1.AlertChannel_Discord{Discord: &apiv1.AlertDiscordConfig{WebhookUrl: "https://discord.com/api/webhooks/1/x"}},
	}}))
	wantCode(t, err, connect.CodeInvalidArgument)

	// SMTP: the stored password is only kept while host, port, security and
	// username stay the same; otherwise it would be sent to another server.
	smtpCfg := func(host, password string) *apiv1.AlertChannel_Smtp {
		return &apiv1.AlertChannel_Smtp{Smtp: &apiv1.AlertSmtpConfig{
			Host: host, Port: 587, Security: apiv1.AlertSmtpSecurity_ALERT_SMTP_SECURITY_STARTTLS,
			Username: "alerts", Password: password, From: "deck@example.org", To: []string{"ops@example.org"}}}
	}
	mr, err := svc.CreateChannel(uctx, connect.NewRequest(&apiv1.CreateAlertChannelRequest{Channel: &apiv1.AlertChannel{
		Name: "Ops Mail", Config: smtpCfg("mail.example.org", "smtp-secret")}}))
	if err != nil {
		t.Fatal(err)
	}
	smtpID := mr.Msg.GetChannel().GetId()
	for _, tc := range []struct {
		host, password string
		want           connect.Code // 0 = ok
	}{
		{host: "MAIL.example.org"},                                    // same server: password kept
		{host: "attacker.example", want: connect.CodeInvalidArgument}, // other server, password kept: refused
		{host: "mail2.example.org", password: "new-secret"},           // other server with a new password
	} {
		_, err := svc.UpdateChannel(uctx, connect.NewRequest(&apiv1.UpdateAlertChannelRequest{Channel: &apiv1.AlertChannel{
			Id: smtpID, Name: "Ops Mail", Config: smtpCfg(tc.host, tc.password)}}))
		if tc.want != 0 {
			wantCode(t, err, tc.want)
		} else if err != nil {
			t.Fatalf("update smtp channel to %s: %v", tc.host, err)
		}
	}
	mail, err := NewDBChannels(q, sealer).LoadChannel(ctx, uuid.MustParse(smtpID))
	if err != nil || mail.Secret != "new-secret" || mail.SMTP.Host != "mail2.example.org" {
		t.Fatalf("smtp channel = %+v, %v", mail, err)
	}
	if _, err := svc.DeleteChannel(uctx, connect.NewRequest(&apiv1.DeleteAlertChannelRequest{Id: smtpID})); err != nil {
		t.Fatal(err)
	}

	tr, err := svc.TestChannel(uctx, connect.NewRequest(&apiv1.TestAlertChannelRequest{ChannelId: ch.GetId()}))
	if err != nil || !tr.Msg.GetOk() {
		t.Fatalf("test channel: %v %v", tr, err)
	}

	// --- rules.
	rule := validRuleProto()
	rule.Name = "CPU hoch"
	rule.Condition = &apiv1.AlertCondition{Kind: &apiv1.AlertCondition_Metric{Metric: &apiv1.AlertMetricThreshold{
		Metric: apiv1.AlertMetric_ALERT_METRIC_CPU, Operator: apiv1.AlertOperator_ALERT_OPERATOR_GT, Threshold: 90}}}
	rule.Scope = &apiv1.AlertScope{Selector: &apiv1.AlertScope_Labels{Labels: &apiv1.AlertLabelSelector{Match: map[string]string{"env": "prod"}}}}
	rule.ChannelIds = []string{ch.GetId()}
	rr, err := svc.CreateRule(uctx, connect.NewRequest(&apiv1.CreateAlertRuleRequest{Rule: rule}))
	if err != nil {
		t.Fatal(err)
	}
	ruleID := rr.Msg.GetRule().GetId()
	if !slices.Equal(rr.Msg.GetRule().GetChannelIds(), []string{ch.GetId()}) {
		t.Fatalf("rule = %v", rr.Msg.GetRule())
	}
	_, err = svc.CreateRule(uctx, connect.NewRequest(&apiv1.CreateAlertRuleRequest{Rule: rule}))
	wantCode(t, err, connect.CodeAlreadyExists)
	bad := validRuleProto()
	bad.Name = "other"
	bad.ChannelIds = []string{uuid.NewString()}
	_, err = svc.CreateRule(uctx, connect.NewRequest(&apiv1.CreateAlertRuleRequest{Rule: bad}))
	wantCode(t, err, connect.CodeInvalidArgument)

	// Cluster scope: the cluster must exist when the rule is saved.
	clusterRule := validRuleProto()
	clusterRule.Name = "cluster web"
	clusterRule.Scope = &apiv1.AlertScope{Selector: &apiv1.AlertScope_Cluster{Cluster: &apiv1.AlertClusterSelector{
		ClusterId: uuid.NewString(), Roles: []string{"web"}}}}
	_, err = svc.CreateRule(uctx, connect.NewRequest(&apiv1.CreateAlertRuleRequest{Rule: clusterRule}))
	wantCode(t, err, connect.CodeInvalidArgument)
	clusterID := uuid.New()
	if _, err := q.CreateLogicalCluster(ctx, sqlc.CreateLogicalClusterParams{ID: clusterID, Name: "web", Type: "generic", Config: []byte("{}")}); err != nil {
		t.Fatal(err)
	}
	clusterRule.Scope.GetCluster().ClusterId = clusterID.String()
	clr, err := svc.CreateRule(uctx, connect.NewRequest(&apiv1.CreateAlertRuleRequest{Rule: clusterRule}))
	if err != nil {
		t.Fatal(err)
	}
	if got := clr.Msg.GetRule().GetScope().GetCluster(); got.GetClusterId() != clusterID.String() || !slices.Equal(got.GetRoles(), []string{"web"}) {
		t.Fatalf("cluster scope = %v", got)
	}
	if _, err := svc.DeleteRule(uctx, connect.NewRequest(&apiv1.DeleteAlertRuleRequest{Id: clr.Msg.GetRule().GetId()})); err != nil {
		t.Fatal(err)
	}

	disk := validRuleProto() // disk > 90 % on any mount, all servers
	dr, err := svc.CreateRule(uctx, connect.NewRequest(&apiv1.CreateAlertRuleRequest{Rule: disk}))
	if err != nil {
		t.Fatal(err)
	}
	disk.Id = dr.Msg.GetRule().GetId()
	disk.Severity = apiv1.AlertSeverity_ALERT_SEVERITY_WARNING
	if ur, err := svc.UpdateRule(uctx, connect.NewRequest(&apiv1.UpdateAlertRuleRequest{Rule: disk})); err != nil ||
		ur.Msg.GetRule().GetSeverity() != apiv1.AlertSeverity_ALERT_SEVERITY_WARNING {
		t.Fatalf("update rule: %v %v", ur, err)
	}
	lr, err := svc.ListRules(uctx, connect.NewRequest(&apiv1.ListAlertRulesRequest{}))
	if err != nil || len(lr.Msg.GetRules()) != 2 {
		t.Fatalf("list rules: %v %v", lr, err)
	}

	// --- metrics: raw samples feed the 1 minute (real-time) aggregate.
	now := time.Now().UTC()
	mustExec(t, pool, `INSERT INTO server_metrics (time, server_id, cpu, cpu_iowait, cpu_steal, load1, load5, load15,
		mem_total, mem_used, mem_available, swap_total, swap_used, net_rx, net_tx, disk_read, disk_write,
		disk_used_percent_max, uptime, processes)
		VALUES ($1, $2, 97, 0, 0, 1, 1, 1, 1000, 500, 500, 0, 0, 0, 0, 0, 0, 95, 100, 10),
		       ($1, $3, 99, 0, 0, 1, 1, 1, 1000, 500, 500, 0, 0, 0, 0, 0, 0, 10, 100, 10)`, now, web, db)
	mustExec(t, pool, `INSERT INTO server_disk_metrics (time, server_id, mountpoint, device, fstype, total, used, inodes_total, inodes_used)
		VALUES ($1, $2, '/', 'sda1', 'ext4', 100, 95, 0, 0), ($1, $2, '/boot', 'sda2', 'ext4', 100, 10, 0, 0)`, now, web)

	disp := &fakeDispatcher{}
	ev, err := NewEvaluator(cfg, EvaluatorDeps{Store: q, Maintenance: NewPGMaintenance(pool), Notify: disp, Hub: hub, Log: log,
		PublicURL: "https://deck.example.org"})
	if err != nil {
		t.Fatal(err)
	}
	if err := ev.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	la, err := svc.ListAlerts(uctx, connect.NewRequest(&apiv1.ListAlertsRequest{States: []apiv1.AlertState{apiv1.AlertState_ALERT_STATE_FIRING}}))
	if err != nil {
		t.Fatal(err)
	}
	if len(la.Msg.GetAlerts()) != 2 {
		t.Fatalf("firing alerts = %v", la.Msg.GetAlerts())
	}
	var cpuAlert *apiv1.Alert
	for _, a := range la.Msg.GetAlerts() {
		if a.GetServerId() != web.String() {
			t.Errorf("alert for unexpected server: %v", a)
		}
		if a.GetRuleId() == ruleID {
			cpuAlert = a
		}
	}
	if cpuAlert == nil || cpuAlert.GetValue() != 97 || cpuAlert.GetRuleName() != "CPU hoch" || cpuAlert.GetServerName() != "web-1" {
		t.Fatalf("cpu alert = %v", cpuAlert)
	}
	if kinds := disp.kinds(); !slices.Equal(kinds, []string{MsgFiring}) { // only the CPU rule has a channel
		t.Fatalf("notifications = %v", kinds)
	}
	// Second tick: deduplicated by fingerprint.
	if err := ev.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	var open int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM alerts WHERE state IN ('pending','firing')`).Scan(&open); err != nil || open != 2 {
		t.Fatalf("open alerts = %d, %v", open, err)
	}

	// --- paging.
	p1, err := svc.ListAlerts(uctx, connect.NewRequest(&apiv1.ListAlertsRequest{PageSize: 1}))
	if err != nil || len(p1.Msg.GetAlerts()) != 1 || p1.Msg.GetNextPageToken() == "" {
		t.Fatalf("page 1: %v %v", p1, err)
	}
	p2, err := svc.ListAlerts(uctx, connect.NewRequest(&apiv1.ListAlertsRequest{PageSize: 1, PageToken: p1.Msg.GetNextPageToken()}))
	if err != nil || len(p2.Msg.GetAlerts()) != 1 || p2.Msg.GetNextPageToken() != "" || p2.Msg.GetAlerts()[0].GetId() == p1.Msg.GetAlerts()[0].GetId() {
		t.Fatalf("page 2: %v %v", p2, err)
	}
	_, err = svc.ListAlerts(uctx, connect.NewRequest(&apiv1.ListAlertsRequest{PageToken: "garbage"}))
	wantCode(t, err, connect.CodeInvalidArgument)

	// --- acknowledge.
	ack, err := svc.AcknowledgeAlert(uctx, connect.NewRequest(&apiv1.AcknowledgeAlertRequest{AlertId: cpuAlert.GetId(), Comment: "schaue ich mir an"}))
	if err != nil || ack.Msg.GetAlert().GetAcknowledgedBy() != "alice" || ack.Msg.GetAlert().GetAcknowledgeComment() != "schaue ich mir an" {
		t.Fatalf("ack: %v %v", ack, err)
	}
	_, err = svc.AcknowledgeAlert(uctx, connect.NewRequest(&apiv1.AcknowledgeAlertRequest{AlertId: cpuAlert.GetId()}))
	wantCode(t, err, connect.CodeFailedPrecondition)
	_, err = svc.AcknowledgeAlert(uctx, connect.NewRequest(&apiv1.AcknowledgeAlertRequest{AlertId: uuid.NewString()}))
	wantCode(t, err, connect.CodeNotFound)

	// --- silence + maintenance suppression.
	sr, err := svc.SilenceAlerts(uctx, connect.NewRequest(&apiv1.SilenceAlertsRequest{RuleId: ruleID, ServerId: web.String(),
		Until: timestamppb.New(time.Now().Add(time.Hour)), Comment: "Wartung"}))
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.SilenceAlerts(uctx, connect.NewRequest(&apiv1.SilenceAlertsRequest{Until: timestamppb.New(time.Now().Add(time.Hour))}))
	wantCode(t, err, connect.CodeInvalidArgument)
	_, err = svc.SilenceAlerts(uctx, connect.NewRequest(&apiv1.SilenceAlertsRequest{ServerId: web.String(), Until: timestamppb.New(time.Now().Add(-time.Hour))}))
	wantCode(t, err, connect.CodeInvalidArgument)
	_, err = svc.SilenceAlerts(uctx, connect.NewRequest(&apiv1.SilenceAlertsRequest{ServerId: uuid.NewString(), Until: timestamppb.New(time.Now().Add(time.Hour))}))
	wantCode(t, err, connect.CodeNotFound)
	if err := ev.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if got := alertSuppressed(t, pool, cpuAlert.GetId()); !got {
		t.Fatal("silenced alert not suppressed")
	}
	ls, err := svc.ListSilences(uctx, connect.NewRequest(&apiv1.ListAlertSilencesRequest{}))
	if err != nil || len(ls.Msg.GetSilences()) != 1 {
		t.Fatalf("silences: %v %v", ls, err)
	}
	if _, err := svc.DeleteSilence(uctx, connect.NewRequest(&apiv1.DeleteAlertSilenceRequest{Id: sr.Msg.GetSilence().GetId()})); err != nil {
		t.Fatal(err)
	}

	// servers.maintenance_until belongs to the maintenance milestone
	// (migration 00004); without it the source reports nothing.
	maint := NewPGMaintenance(pool)
	if m, err := maint.MaintenanceUntil(ctx); err != nil || len(m) != 0 {
		t.Fatalf("maintenance without windows: %v %v", m, err)
	}
	mustExec(t, pool, `ALTER TABLE servers ADD COLUMN IF NOT EXISTS maintenance_until timestamptz`)
	mustExec(t, pool, `UPDATE servers SET maintenance_until = now() + interval '1 hour' WHERE id = $1`, web)
	maint = NewPGMaintenance(pool)
	m, err := maint.MaintenanceUntil(ctx)
	if err != nil || len(m) != 1 || m[web].IsZero() {
		t.Fatalf("maintenance: %v %v", m, err)
	}
	if err := ev.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if !alertSuppressed(t, pool, cpuAlert.GetId()) {
		t.Fatal("alert of a server in maintenance not suppressed")
	}
	mustExec(t, pool, `UPDATE servers SET maintenance_until = NULL WHERE id = $1`, web)

	// --- watch stream got pending/firing and the acknowledgement.
	var types []apiv1.AlertEventType
	for len(watch.C) > 0 {
		types = append(types, (<-watch.C).GetType())
	}
	if !slices.Contains(types, apiv1.AlertEventType_ALERT_EVENT_TYPE_FIRING) || !slices.Contains(types, apiv1.AlertEventType_ALERT_EVENT_TYPE_ACKNOWLEDGED) {
		t.Fatalf("watch events = %v", types)
	}

	// --- delete rule cascades its alerts; delete channel.
	if _, err := svc.DeleteRule(uctx, connect.NewRequest(&apiv1.DeleteAlertRuleRequest{Id: ruleID})); err != nil {
		t.Fatal(err)
	}
	_, err = svc.GetRule(uctx, connect.NewRequest(&apiv1.GetAlertRuleRequest{Id: ruleID}))
	wantCode(t, err, connect.CodeNotFound)
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM alerts WHERE rule_id = $1`, uuid.MustParse(ruleID)).Scan(&open); err != nil || open != 0 {
		t.Fatalf("alerts of deleted rule = %d, %v", open, err)
	}
	if _, err := svc.DeleteChannel(uctx, connect.NewRequest(&apiv1.DeleteAlertChannelRequest{Id: ch.GetId()})); err != nil {
		t.Fatal(err)
	}
	if err := ev.Tick(ctx); err != nil {
		t.Fatal(err)
	}

	// --- audit: every change recorded, failures included, chain intact.
	rows, err := pool.Query(ctx, `SELECT action, result FROM audit_log ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var a, r string
		if err := rows.Scan(&a, &r); err != nil {
			t.Fatal(err)
		}
		got = append(got, a+":"+r)
	}
	rows.Close()
	for _, want := range []string{
		"alert.channel.create:ok", "alert.channel.update:ok", "alert.channel.update:error", "alert.channel.test:ok",
		"alert.rule.create:ok", "alert.rule.create:error", "alert.rule.update:ok", "alert.acknowledge:ok", "alert.acknowledge:error",
		"alert.silence.create:ok", "alert.silence.create:error", "alert.silence.delete:ok", "alert.rule.delete:ok", "alert.channel.delete:ok",
	} {
		if !slices.Contains(got, want) {
			t.Errorf("audit log misses %s (have %v)", want, got)
		}
	}
	var details string
	if err := pool.QueryRow(ctx, `SELECT string_agg(details::text, ' ') FROM audit_log`).Scan(&details); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains([]byte(details), []byte(testToken)) {
		t.Fatal("audit log contains the bot token")
	}
	if broken, err := al.Verify(ctx); err != nil || broken != 0 {
		t.Fatalf("audit chain broken at %d: %v", broken, err)
	}
}

func alertSuppressed(t *testing.T, pool *pgxpool.Pool, id string) bool {
	t.Helper()
	var s bool
	if err := pool.QueryRow(context.Background(), `SELECT suppressed FROM alerts WHERE id = $1`, uuid.MustParse(id)).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func mustExec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func wantCode(t *testing.T, err error, code connect.Code) {
	t.Helper()
	var cerr *connect.Error
	if !errors.As(err, &cerr) || cerr.Code() != code {
		t.Fatalf("err = %v, want code %v", err, code)
	}
}
