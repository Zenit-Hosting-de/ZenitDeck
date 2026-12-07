package alerts

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/mail"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/enroll"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// Severities.
const (
	SeverityInfo     = "info"
	SeverityWarning  = "warning"
	SeverityCritical = "critical"
)

// Condition kinds (alert_rules.condition_kind).
const (
	KindMetric        = "metric"
	KindServerOffline = "server_offline"
	KindUnitFailed    = "unit_failed"
	KindAgentEvent    = "agent_event"
)

// Metrics of metric threshold rules.
const (
	MetricCPU             = "cpu"
	MetricMemUsedPercent  = "mem_used_percent"
	MetricDiskUsedPercent = "disk_used_percent"
	MetricLoad1PerCPU     = "load1_per_cpu"
	MetricSwapUsedPercent = "swap_used_percent"
	MetricNetRx           = "net_rx"
	MetricNetTx           = "net_tx"
)

// Comparison operators.
const (
	OpGT  = ">"
	OpGTE = ">="
	OpLT  = "<"
	OpLTE = "<="
)

// Alert states (alerts.state).
const (
	StatePending  = "pending"
	StateFiring   = "firing"
	StateResolved = "resolved"
)

// Channel kinds (alert_channels.kind).
const (
	ChannelSMTP     = "smtp"
	ChannelDiscord  = "discord"
	ChannelTelegram = "telegram"
)

// SMTP security modes.
const (
	SMTPStartTLS = "starttls"
	SMTPTLS      = "tls"
)

// Agent event kinds evaluated by the alerting (sent by the agent as
// agentv1.Event{kind, attributes{"unit": ...}}).
const (
	EventUnitFailed    = "unit_failed"
	EventUnitRecovered = "unit_recovered"
	// EventRebootRequired / EventRebootNotRequired report a change of the
	// reboot-required state (policy.packages); reboot_not_required resolves
	// open agent_event alerts of kind reboot_required on the same server.
	EventRebootRequired    = "reboot_required"
	EventRebootNotRequired = "reboot_not_required"
	// EventAttrUnit is the attribute carrying the systemd unit name.
	EventAttrUnit = "unit"
)

const (
	maxNameLen        = 100
	maxDescriptionLen = 1000
	maxCommentLen     = 1000
	maxMountpointLen  = 256
	maxPatternLen     = 256
	maxSecretLen      = 2048
)

var (
	eventKindRe     = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)
	unitPatternRe   = regexp.MustCompile(`^[A-Za-z0-9@:._\\*?\[\]!^-]{1,256}$`)
	hostnameLabelRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	discordPathRe   = regexp.MustCompile(`^/api/webhooks/[0-9]{1,32}/[A-Za-z0-9_-]{1,128}$`)
	telegramTokenRe = regexp.MustCompile(`^[0-9]{1,20}:[A-Za-z0-9_-]{20,128}$`)
	telegramChatRe  = regexp.MustCompile(`^(-?[0-9]{1,20}|@[A-Za-z][A-Za-z0-9_]{3,31})$`)
)

// Scope selects servers. Exactly one of the fields is set.
type Scope struct {
	All       bool              `json:"all,omitempty"`
	Labels    map[string]string `json:"labels,omitempty"`
	ServerIDs []uuid.UUID       `json:"server_ids,omitempty"`
	Cluster   *ClusterScope     `json:"cluster,omitempty"`
}

// ClusterScope selects the members of a logical cluster, optionally only
// those carrying at least one of Roles. Membership is resolved on every
// evaluation.
type ClusterScope struct {
	ID    uuid.UUID `json:"id"`
	Roles []string  `json:"roles,omitempty"`
}

// Memberships maps a cluster id to the roles a server has in it.
type Memberships map[uuid.UUID][]string

// Matches reports whether a server with the given labels and cluster
// memberships is in scope.
func (s Scope) Matches(id uuid.UUID, labels map[string]string, clusters Memberships) bool {
	switch {
	case s.All:
		return true
	case s.Cluster != nil:
		roles, ok := clusters[s.Cluster.ID]
		if !ok {
			return false
		}
		if len(s.Cluster.Roles) == 0 {
			return true
		}
		return slices.ContainsFunc(s.Cluster.Roles, func(r string) bool { return slices.Contains(roles, r) })
	case len(s.Labels) > 0:
		for k, v := range s.Labels {
			if got, ok := labels[k]; !ok || got != v {
				return false
			}
		}
		return true
	case len(s.ServerIDs) > 0:
		return slices.Contains(s.ServerIDs, id)
	}
	return false
}

// MetricCondition is a threshold on a metric of the 1 minute aggregate.
type MetricCondition struct {
	Metric     string  `json:"metric"`
	Mountpoint string  `json:"mountpoint,omitempty"`
	Operator   string  `json:"operator"`
	Threshold  float64 `json:"threshold"`
	ForSeconds uint32  `json:"for_seconds"`
}

// Compare applies the operator.
func (m MetricCondition) Compare(v float64) bool {
	switch m.Operator {
	case OpGT:
		return v > m.Threshold
	case OpGTE:
		return v >= m.Threshold
	case OpLT:
		return v < m.Threshold
	case OpLTE:
		return v <= m.Threshold
	}
	return false
}

// OfflineCondition fires when a server is offline for ForSeconds.
type OfflineCondition struct {
	ForSeconds uint32 `json:"for_seconds"`
}

// UnitFailedCondition fires on unit_failed events of matching units.
type UnitFailedCondition struct {
	Patterns           []string `json:"unit_patterns"`
	AutoResolveSeconds uint32   `json:"auto_resolve_seconds,omitempty"`
}

// MatchUnit reports whether unit matches one of the patterns.
func (u UnitFailedCondition) MatchUnit(unit string) bool {
	for _, p := range u.Patterns {
		if ok, err := path.Match(p, unit); err == nil && ok {
			return true
		}
	}
	return false
}

// AgentEventCondition fires on agent events of Kind.
type AgentEventCondition struct {
	Kind               string `json:"kind"`
	AutoResolveSeconds uint32 `json:"auto_resolve_seconds,omitempty"`
}

// Condition is the condition of a rule; exactly one field is set.
type Condition struct {
	Metric     *MetricCondition     `json:"metric,omitempty"`
	Offline    *OfflineCondition    `json:"server_offline,omitempty"`
	UnitFailed *UnitFailedCondition `json:"unit_failed,omitempty"`
	AgentEvent *AgentEventCondition `json:"agent_event,omitempty"`
}

// Kind returns the condition kind.
func (c Condition) Kind() string {
	switch {
	case c.Metric != nil:
		return KindMetric
	case c.Offline != nil:
		return KindServerOffline
	case c.UnitFailed != nil:
		return KindUnitFailed
	case c.AgentEvent != nil:
		return KindAgentEvent
	}
	return ""
}

// ForDuration is the time the condition must hold before the alert fires.
func (c Condition) ForDuration() time.Duration {
	switch {
	case c.Metric != nil:
		return time.Duration(c.Metric.ForSeconds) * time.Second
	case c.Offline != nil:
		return time.Duration(c.Offline.ForSeconds) * time.Second
	}
	return 0
}

// autoResolve returns the auto resolve time of event conditions.
func (c Condition) autoResolve(def time.Duration) time.Duration {
	var s uint32
	switch {
	case c.UnitFailed != nil:
		s = c.UnitFailed.AutoResolveSeconds
	case c.AgentEvent != nil:
		s = c.AgentEvent.AutoResolveSeconds
	default:
		return 0
	}
	if s == 0 {
		return def
	}
	return time.Duration(s) * time.Second
}

// isEvent reports whether the condition is driven by agent events.
func (c Condition) isEvent() bool { return c.UnitFailed != nil || c.AgentEvent != nil }

// Rule is a validated alert rule.
type Rule struct {
	ID             uuid.UUID
	Name           string
	Description    string
	Scope          Scope
	Condition      Condition
	Severity       string
	ChannelIDs     []uuid.UUID
	RepeatInterval time.Duration
	Enabled        bool
	SendResolved   bool
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// ruleFromRow decodes a stored rule.
func ruleFromRow(r sqlc.AlertRule, channels []uuid.UUID) (Rule, error) {
	out := Rule{
		ID: r.ID, Name: r.Name, Description: r.Description, Severity: r.Severity,
		ChannelIDs: channels, RepeatInterval: time.Duration(r.RepeatIntervalSeconds) * time.Second,
		Enabled: r.Enabled, SendResolved: r.SendResolved, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
	if err := json.Unmarshal(r.Scope, &out.Scope); err != nil {
		return Rule{}, fmt.Errorf("rule %s: decode scope: %w", r.ID, err)
	}
	if err := json.Unmarshal(r.Condition, &out.Condition); err != nil {
		return Rule{}, fmt.Errorf("rule %s: decode condition: %w", r.ID, err)
	}
	if out.Condition.Kind() != r.ConditionKind {
		return Rule{}, fmt.Errorf("rule %s: condition does not match kind %q", r.ID, r.ConditionKind)
	}
	return out, nil
}

// ---------------------------------------------------------------- proto -> rule

var (
	severityFromProto = map[apiv1.AlertSeverity]string{
		apiv1.AlertSeverity_ALERT_SEVERITY_INFO:     SeverityInfo,
		apiv1.AlertSeverity_ALERT_SEVERITY_WARNING:  SeverityWarning,
		apiv1.AlertSeverity_ALERT_SEVERITY_CRITICAL: SeverityCritical,
	}
	metricFromProto = map[apiv1.AlertMetric]string{
		apiv1.AlertMetric_ALERT_METRIC_CPU:               MetricCPU,
		apiv1.AlertMetric_ALERT_METRIC_MEM_USED_PERCENT:  MetricMemUsedPercent,
		apiv1.AlertMetric_ALERT_METRIC_DISK_USED_PERCENT: MetricDiskUsedPercent,
		apiv1.AlertMetric_ALERT_METRIC_LOAD1_PER_CPU:     MetricLoad1PerCPU,
		apiv1.AlertMetric_ALERT_METRIC_SWAP_USED_PERCENT: MetricSwapUsedPercent,
		apiv1.AlertMetric_ALERT_METRIC_NET_RX:            MetricNetRx,
		apiv1.AlertMetric_ALERT_METRIC_NET_TX:            MetricNetTx,
	}
	operatorFromProto = map[apiv1.AlertOperator]string{
		apiv1.AlertOperator_ALERT_OPERATOR_GT:  OpGT,
		apiv1.AlertOperator_ALERT_OPERATOR_GTE: OpGTE,
		apiv1.AlertOperator_ALERT_OPERATOR_LT:  OpLT,
		apiv1.AlertOperator_ALERT_OPERATOR_LTE: OpLTE,
	}
	smtpSecurityFromProto = map[apiv1.AlertSmtpSecurity]string{
		apiv1.AlertSmtpSecurity_ALERT_SMTP_SECURITY_STARTTLS: SMTPStartTLS,
		apiv1.AlertSmtpSecurity_ALERT_SMTP_SECURITY_TLS:      SMTPTLS,
	}
)

func invert[K comparable, V comparable](m map[K]V) map[V]K {
	out := make(map[V]K, len(m))
	for k, v := range m {
		out[v] = k
	}
	return out
}

var (
	severityToProto     = invert(severityFromProto)
	metricToProto       = invert(metricFromProto)
	operatorToProto     = invert(operatorFromProto)
	smtpSecurityToProto = invert(smtpSecurityFromProto)
)

// isPercentMetric reports whether the metric is a percentage (0..100).
func isPercentMetric(m string) bool {
	switch m {
	case MetricCPU, MetricMemUsedPercent, MetricDiskUsedPercent, MetricSwapUsedPercent:
		return true
	}
	return false
}

// RuleFromProto validates an API rule. channelIDs are parsed but their
// existence is checked by the caller (database).
func RuleFromProto(pb *apiv1.AlertRule, cfg Config) (Rule, error) {
	if pb == nil {
		return Rule{}, errors.New("rule is required")
	}
	r := Rule{Enabled: pb.GetEnabled(), SendResolved: pb.GetSendResolved()}
	var err error
	if r.Name, err = validName("name", pb.GetName()); err != nil {
		return Rule{}, err
	}
	if r.Description, err = validText("description", pb.GetDescription(), maxDescriptionLen, true); err != nil {
		return Rule{}, err
	}
	if r.Scope, err = scopeFromProto(pb.GetScope(), cfg); err != nil {
		return Rule{}, err
	}
	if r.Condition, err = conditionFromProto(pb.GetCondition(), cfg); err != nil {
		return Rule{}, err
	}
	sev, ok := severityFromProto[pb.GetSeverity()]
	if !ok {
		return Rule{}, errors.New("severity is required")
	}
	r.Severity = sev
	if len(pb.GetChannelIds()) > cfg.MaxChannelsPerRule {
		return Rule{}, fmt.Errorf("at most %d channels per rule", cfg.MaxChannelsPerRule)
	}
	if r.ChannelIDs, err = parseIDList("channel id", pb.GetChannelIds()); err != nil {
		return Rule{}, err
	}
	if s := pb.GetRepeatIntervalSeconds(); s > 0 {
		d := time.Duration(s) * time.Second
		if d < cfg.MinRepeatInterval.Duration || d > cfg.MaxRepeatInterval.Duration {
			return Rule{}, fmt.Errorf("repeat_interval_seconds must be 0 or between %d and %d",
				int64(cfg.MinRepeatInterval.Seconds()), int64(cfg.MaxRepeatInterval.Seconds()))
		}
		r.RepeatInterval = d
	}
	return r, nil
}

func scopeFromProto(pb *apiv1.AlertScope, cfg Config) (Scope, error) {
	switch sel := pb.GetSelector().(type) {
	case *apiv1.AlertScope_AllServers:
		if !sel.AllServers {
			return Scope{}, errors.New("scope.all_servers must be true when set")
		}
		return Scope{All: true}, nil
	case *apiv1.AlertScope_Labels:
		m := sel.Labels.GetMatch()
		if len(m) == 0 {
			return Scope{}, errors.New("scope.labels must contain at least one label")
		}
		if err := enroll.ValidateLabels(m); err != nil {
			return Scope{}, fmt.Errorf("scope.labels: %w", err)
		}
		return Scope{Labels: m}, nil
	case *apiv1.AlertScope_ServerIds:
		raw := sel.ServerIds.GetIds()
		if len(raw) == 0 {
			return Scope{}, errors.New("scope.server_ids must contain at least one server")
		}
		if len(raw) > cfg.MaxScopeServers {
			return Scope{}, fmt.Errorf("scope.server_ids: at most %d servers", cfg.MaxScopeServers)
		}
		ids, err := parseIDList("server id", raw)
		if err != nil {
			return Scope{}, err
		}
		return Scope{ServerIDs: ids}, nil
	case *apiv1.AlertScope_Cluster:
		id, err := uuid.Parse(sel.Cluster.GetClusterId())
		if err != nil {
			return Scope{}, errors.New("scope.cluster.cluster_id must be a UUID")
		}
		roles, err := clustertypes.NormalizeRoles(sel.Cluster.GetRoles())
		if err != nil {
			return Scope{}, fmt.Errorf("scope.cluster.roles: %w", err)
		}
		cs := &ClusterScope{ID: id}
		if len(roles) > 0 {
			cs.Roles = roles
		}
		return Scope{Cluster: cs}, nil
	}
	return Scope{}, errors.New("scope is required")
}

func conditionFromProto(pb *apiv1.AlertCondition, cfg Config) (Condition, error) {
	maxFor := uint32(cfg.MaxForDuration.Seconds())
	maxAuto := uint32(cfg.MaxAutoResolve.Seconds())
	switch k := pb.GetKind().(type) {
	case *apiv1.AlertCondition_Metric:
		m := k.Metric
		metric, ok := metricFromProto[m.GetMetric()]
		if !ok {
			return Condition{}, errors.New("condition.metric.metric is required")
		}
		op, ok := operatorFromProto[m.GetOperator()]
		if !ok {
			return Condition{}, errors.New("condition.metric.operator is required")
		}
		th := m.GetThreshold()
		if math.IsNaN(th) || math.IsInf(th, 0) || th < 0 {
			return Condition{}, errors.New("condition.metric.threshold must be a finite, non-negative number")
		}
		if isPercentMetric(metric) && th > 100 {
			return Condition{}, errors.New("condition.metric.threshold must be between 0 and 100 for percentages")
		}
		if m.GetForSeconds() > maxFor {
			return Condition{}, fmt.Errorf("condition.metric.for_seconds must be at most %d", maxFor)
		}
		mc := &MetricCondition{Metric: metric, Operator: op, Threshold: th, ForSeconds: m.GetForSeconds()}
		if mp := m.GetMountpoint(); mp != "" {
			if metric != MetricDiskUsedPercent {
				return Condition{}, errors.New("condition.metric.mountpoint is only allowed for disk_used_percent")
			}
			if err := validMountpoint(mp); err != nil {
				return Condition{}, err
			}
			mc.Mountpoint = mp
		}
		return Condition{Metric: mc}, nil
	case *apiv1.AlertCondition_ServerOffline:
		if k.ServerOffline.GetForSeconds() > maxFor {
			return Condition{}, fmt.Errorf("condition.server_offline.for_seconds must be at most %d", maxFor)
		}
		return Condition{Offline: &OfflineCondition{ForSeconds: k.ServerOffline.GetForSeconds()}}, nil
	case *apiv1.AlertCondition_UnitFailed:
		pats := k.UnitFailed.GetUnitPatterns()
		if len(pats) == 0 || len(pats) > cfg.MaxUnitPatterns {
			return Condition{}, fmt.Errorf("condition.unit_failed.unit_patterns must contain 1 to %d patterns", cfg.MaxUnitPatterns)
		}
		seen := map[string]bool{}
		out := make([]string, 0, len(pats))
		for _, p := range pats {
			if !unitPatternRe.MatchString(p) {
				return Condition{}, fmt.Errorf("invalid unit pattern %q", p)
			}
			if _, err := path.Match(p, ""); err != nil {
				return Condition{}, fmt.Errorf("invalid unit pattern %q: %w", p, err)
			}
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
		if a := k.UnitFailed.GetAutoResolveSeconds(); a != 0 && (a < 60 || a > maxAuto) {
			return Condition{}, fmt.Errorf("condition.unit_failed.auto_resolve_seconds must be 0 or between 60 and %d", maxAuto)
		}
		return Condition{UnitFailed: &UnitFailedCondition{Patterns: out, AutoResolveSeconds: k.UnitFailed.GetAutoResolveSeconds()}}, nil
	case *apiv1.AlertCondition_AgentEvent:
		kind := k.AgentEvent.GetKind()
		if !eventKindRe.MatchString(kind) {
			return Condition{}, errors.New("condition.agent_event.kind must match ^[a-z][a-z0-9_.-]{0,63}$")
		}
		if a := k.AgentEvent.GetAutoResolveSeconds(); a != 0 && (a < 60 || a > maxAuto) {
			return Condition{}, fmt.Errorf("condition.agent_event.auto_resolve_seconds must be 0 or between 60 and %d", maxAuto)
		}
		return Condition{AgentEvent: &AgentEventCondition{Kind: kind, AutoResolveSeconds: k.AgentEvent.GetAutoResolveSeconds()}}, nil
	}
	return Condition{}, errors.New("condition is required")
}

// Proto converts the rule for the API.
func (r Rule) Proto() *apiv1.AlertRule {
	pb := &apiv1.AlertRule{
		Id: r.ID.String(), Name: r.Name, Description: r.Description,
		Severity: severityToProto[r.Severity], RepeatIntervalSeconds: uint32(r.RepeatInterval / time.Second),
		Enabled: r.Enabled, SendResolved: r.SendResolved,
		CreatedAt: timestamppb.New(r.CreatedAt), UpdatedAt: timestamppb.New(r.UpdatedAt),
		Scope: &apiv1.AlertScope{}, Condition: &apiv1.AlertCondition{},
	}
	for _, id := range r.ChannelIDs {
		pb.ChannelIds = append(pb.ChannelIds, id.String())
	}
	switch {
	case r.Scope.All:
		pb.Scope.Selector = &apiv1.AlertScope_AllServers{AllServers: true}
	case len(r.Scope.Labels) > 0:
		pb.Scope.Selector = &apiv1.AlertScope_Labels{Labels: &apiv1.AlertLabelSelector{Match: r.Scope.Labels}}
	case len(r.Scope.ServerIDs) > 0:
		ids := make([]string, len(r.Scope.ServerIDs))
		for i, id := range r.Scope.ServerIDs {
			ids[i] = id.String()
		}
		pb.Scope.Selector = &apiv1.AlertScope_ServerIds{ServerIds: &apiv1.AlertServerIDs{Ids: ids}}
	case r.Scope.Cluster != nil:
		pb.Scope.Selector = &apiv1.AlertScope_Cluster{Cluster: &apiv1.AlertClusterSelector{
			ClusterId: r.Scope.Cluster.ID.String(), Roles: slices.Clone(r.Scope.Cluster.Roles)}}
	}
	c := r.Condition
	switch {
	case c.Metric != nil:
		pb.Condition.Kind = &apiv1.AlertCondition_Metric{Metric: &apiv1.AlertMetricThreshold{
			Metric: metricToProto[c.Metric.Metric], Mountpoint: c.Metric.Mountpoint, Operator: operatorToProto[c.Metric.Operator],
			Threshold: c.Metric.Threshold, ForSeconds: c.Metric.ForSeconds,
		}}
	case c.Offline != nil:
		pb.Condition.Kind = &apiv1.AlertCondition_ServerOffline{ServerOffline: &apiv1.AlertServerOffline{ForSeconds: c.Offline.ForSeconds}}
	case c.UnitFailed != nil:
		pb.Condition.Kind = &apiv1.AlertCondition_UnitFailed{UnitFailed: &apiv1.AlertUnitFailed{
			UnitPatterns: c.UnitFailed.Patterns, AutoResolveSeconds: c.UnitFailed.AutoResolveSeconds,
		}}
	case c.AgentEvent != nil:
		pb.Condition.Kind = &apiv1.AlertCondition_AgentEvent{AgentEvent: &apiv1.AlertAgentEvent{
			Kind: c.AgentEvent.Kind, AutoResolveSeconds: c.AgentEvent.AutoResolveSeconds,
		}}
	}
	return pb
}

// ---------------------------------------------------------------- channels

// SMTPSettings are the non-secret settings of a mail channel.
type SMTPSettings struct {
	Host     string   `json:"host"`
	Port     int      `json:"port"`
	Security string   `json:"security"`
	Username string   `json:"username,omitempty"`
	From     string   `json:"from"`
	To       []string `json:"to"`
}

// TelegramSettings are the non-secret settings of a Telegram channel.
type TelegramSettings struct {
	ChatID string `json:"chat_id"`
}

// channelConfig is the JSON stored in alert_channels.config.
type channelConfig struct {
	SMTP     *SMTPSettings     `json:"smtp,omitempty"`
	Telegram *TelegramSettings `json:"telegram,omitempty"`
}

// Channel is a notification channel. Secret is the decrypted secret (SMTP
// password, Discord webhook URL or Telegram bot token); it is only filled when
// loaded for delivery and must never leave the panel.
type Channel struct {
	ID        uuid.UUID
	Name      string
	Kind      string
	Enabled   bool
	SMTP      *SMTPSettings
	Telegram  *TelegramSettings
	HasSecret bool
	Secret    string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// String never prints the secret.
func (c Channel) String() string { return fmt.Sprintf("channel %s (%s, %s)", c.Name, c.Kind, c.ID) }

// channelFromRow decodes a stored channel without its secret.
func channelFromRow(r sqlc.AlertChannel) (Channel, error) {
	c := Channel{ID: r.ID, Name: r.Name, Kind: r.Kind, Enabled: r.Enabled, HasSecret: len(r.SecretEnc) > 0,
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}
	var cc channelConfig
	if err := json.Unmarshal(r.Config, &cc); err != nil {
		return Channel{}, fmt.Errorf("channel %s: decode config: %w", r.ID, err)
	}
	c.SMTP, c.Telegram = cc.SMTP, cc.Telegram
	switch {
	case c.Kind == ChannelSMTP && c.SMTP == nil, c.Kind == ChannelTelegram && c.Telegram == nil:
		return Channel{}, fmt.Errorf("channel %s: config missing for kind %s", r.ID, r.Kind)
	}
	return c, nil
}

func (c Channel) configJSON() ([]byte, error) {
	return json.Marshal(channelConfig{SMTP: c.SMTP, Telegram: c.Telegram})
}

// Proto converts the channel for the API. Secrets are never included.
func (c Channel) Proto() *apiv1.AlertChannel {
	pb := &apiv1.AlertChannel{Id: c.ID.String(), Name: c.Name, Enabled: c.Enabled,
		CreatedAt: timestamppb.New(c.CreatedAt), UpdatedAt: timestamppb.New(c.UpdatedAt)}
	switch c.Kind {
	case ChannelSMTP:
		pb.Kind = apiv1.AlertChannelKind_ALERT_CHANNEL_KIND_SMTP
		s := c.SMTP
		if s == nil {
			s = &SMTPSettings{}
		}
		pb.Config = &apiv1.AlertChannel_Smtp{Smtp: &apiv1.AlertSmtpConfig{
			Host: s.Host, Port: uint32(max(s.Port, 0)), Security: smtpSecurityToProto[s.Security], Username: s.Username,
			HasPassword: c.HasSecret, From: s.From, To: s.To,
		}}
	case ChannelDiscord:
		pb.Kind = apiv1.AlertChannelKind_ALERT_CHANNEL_KIND_DISCORD
		pb.Config = &apiv1.AlertChannel_Discord{Discord: &apiv1.AlertDiscordConfig{HasWebhookUrl: c.HasSecret}}
	case ChannelTelegram:
		pb.Kind = apiv1.AlertChannelKind_ALERT_CHANNEL_KIND_TELEGRAM
		chat := ""
		if c.Telegram != nil {
			chat = c.Telegram.ChatID
		}
		pb.Config = &apiv1.AlertChannel_Telegram{Telegram: &apiv1.AlertTelegramConfig{HasBotToken: c.HasSecret, ChatId: chat}}
	}
	return pb
}

// ChannelFromProto validates an API channel. secret is the new secret, empty
// when the request did not set one; requireSecret is true on create.
func ChannelFromProto(pb *apiv1.AlertChannel, cfg Config, requireSecret bool) (c Channel, secret string, err error) {
	if pb == nil {
		return Channel{}, "", errors.New("channel is required")
	}
	c = Channel{Enabled: pb.GetEnabled()}
	if c.Name, err = validName("name", pb.GetName()); err != nil {
		return Channel{}, "", err
	}
	switch k := pb.GetConfig().(type) {
	case *apiv1.AlertChannel_Smtp:
		c.Kind = ChannelSMTP
		s, err := smtpFromProto(k.Smtp, cfg)
		if err != nil {
			return Channel{}, "", err
		}
		c.SMTP = s
		secret = k.Smtp.GetPassword()
		if len(secret) > maxSecretLen || strings.ContainsAny(secret, "\r\n\x00") {
			return Channel{}, "", errors.New("smtp.password is invalid")
		}
		// A password is only needed with a username; it is optional otherwise.
		if requireSecret && s.Username != "" && secret == "" {
			return Channel{}, "", errors.New("smtp.password is required when a username is set")
		}
		return c, secret, nil
	case *apiv1.AlertChannel_Discord:
		c.Kind = ChannelDiscord
		secret = k.Discord.GetWebhookUrl()
		if secret != "" {
			if err := ValidateDiscordWebhook(secret, cfg); err != nil {
				return Channel{}, "", err
			}
		} else if requireSecret {
			return Channel{}, "", errors.New("discord.webhook_url is required")
		}
		return c, secret, nil
	case *apiv1.AlertChannel_Telegram:
		c.Kind = ChannelTelegram
		chat := k.Telegram.GetChatId()
		if !telegramChatRe.MatchString(chat) {
			return Channel{}, "", errors.New("telegram.chat_id must be a numeric chat id or @channelname")
		}
		c.Telegram = &TelegramSettings{ChatID: chat}
		secret = k.Telegram.GetBotToken()
		if secret != "" {
			if !telegramTokenRe.MatchString(secret) {
				return Channel{}, "", errors.New("telegram.bot_token has an invalid format")
			}
		} else if requireSecret {
			return Channel{}, "", errors.New("telegram.bot_token is required")
		}
		return c, secret, nil
	}
	return Channel{}, "", errors.New("channel config (smtp, discord or telegram) is required")
}

func smtpFromProto(pb *apiv1.AlertSmtpConfig, cfg Config) (*SMTPSettings, error) {
	host := strings.TrimSpace(pb.GetHost())
	if !validHostname(host) && !validIP(host) {
		return nil, errors.New("smtp.host must be a hostname or IP address")
	}
	sec, ok := smtpSecurityFromProto[pb.GetSecurity()]
	if !ok {
		return nil, errors.New("smtp.security is required (STARTTLS or TLS)")
	}
	port := int(pb.GetPort())
	switch {
	case port == 0 && sec == SMTPTLS:
		port = 465
	case port == 0:
		port = 587
	case port > 65535:
		return nil, errors.New("smtp.port must be between 1 and 65535")
	}
	user := pb.GetUsername()
	if _, err := validText("smtp.username", user, 256, false); err != nil {
		return nil, err
	}
	from, err := validAddress("smtp.from", pb.GetFrom())
	if err != nil {
		return nil, err
	}
	if len(pb.GetTo()) == 0 || len(pb.GetTo()) > cfg.MaxRecipients {
		return nil, fmt.Errorf("smtp.to must contain 1 to %d recipients", cfg.MaxRecipients)
	}
	to := make([]string, 0, len(pb.GetTo()))
	for _, raw := range pb.GetTo() {
		a, err := validAddress("smtp.to", raw)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(to, a) {
			to = append(to, a)
		}
	}
	return &SMTPSettings{Host: host, Port: port, Security: sec, Username: user, From: from, To: to}, nil
}

// ValidateDiscordWebhook checks a webhook URL: https, an allowed host, the
// webhook path and nothing else (no credentials, query or fragment).
func ValidateDiscordWebhook(raw string, cfg Config) error {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 512 {
		return errors.New("discord.webhook_url is not a valid URL")
	}
	if u.Scheme != "https" {
		return errors.New("discord.webhook_url must use https")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return errors.New("discord.webhook_url must not contain credentials, query or fragment")
	}
	if !cfg.discordHostAllowed(u.Hostname()) {
		return fmt.Errorf("discord.webhook_url host must be one of %s", strings.Join(cfg.Discord.AllowedHosts, ", "))
	}
	if !discordPathRe.MatchString(u.EscapedPath()) {
		return errors.New("discord.webhook_url must look like https://discord.com/api/webhooks/<id>/<token>")
	}
	return nil
}

// ---------------------------------------------------------------- helpers

func validName(field, s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", fmt.Errorf("%s is required", field)
	}
	return validText(field, s, maxNameLen, false)
}

// validText rejects invalid UTF-8, control characters (newlines only when
// multiline) and overlong values.
func validText(field, s string, maxLen int, multiline bool) (string, error) {
	if !utf8.ValidString(s) {
		return "", fmt.Errorf("%s is not valid UTF-8", field)
	}
	if utf8.RuneCountInString(s) > maxLen {
		return "", fmt.Errorf("%s must be at most %d characters", field, maxLen)
	}
	for _, r := range s {
		if unicode.IsControl(r) && (!multiline || (r != '\n' && r != '\t')) {
			return "", fmt.Errorf("%s contains control characters", field)
		}
	}
	return s, nil
}

func validMountpoint(mp string) error {
	if len(mp) > maxMountpointLen || !strings.HasPrefix(mp, "/") || path.Clean(mp) != mp {
		return errors.New("condition.metric.mountpoint must be a clean absolute path")
	}
	if _, err := validText("condition.metric.mountpoint", mp, maxMountpointLen, false); err != nil {
		return err
	}
	return nil
}

func validAddress(field, raw string) (string, error) {
	if len(raw) > 320 || strings.ContainsAny(raw, "\r\n") {
		return "", fmt.Errorf("%s: invalid address", field)
	}
	a, err := mail.ParseAddress(raw)
	if err != nil {
		return "", fmt.Errorf("%s: invalid address %q", field, raw)
	}
	return a.String(), nil
}

func validHostname(h string) bool {
	if h == "" || len(h) > 253 {
		return false
	}
	for _, l := range strings.Split(strings.TrimSuffix(h, "."), ".") {
		if !hostnameLabelRe.MatchString(l) {
			return false
		}
	}
	return true
}

func validIP(h string) bool { return net.ParseIP(h) != nil }

func parseIDList(what string, raw []string) ([]uuid.UUID, error) {
	out := make([]uuid.UUID, 0, len(raw))
	for _, s := range raw {
		id, err := parseID(what, s)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out, nil
}

func parseID(what, s string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil || id == uuid.Nil || len(s) != 36 {
		return uuid.Nil, fmt.Errorf("invalid %s", what)
	}
	return id, nil
}
