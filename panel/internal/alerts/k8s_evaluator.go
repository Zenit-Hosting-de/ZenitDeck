package alerts

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

// K8sSource delivers the latest monitoring state of every monitored cluster
// (implemented by k8smonitor.Monitor.K8sClusterStates).
type K8sSource interface {
	K8sClusterStates(ctx context.Context) ([]K8sClusterState, error)
}

// K8sStore is the storage of Kubernetes alerts (*sqlc.Queries).
type K8sStore interface {
	ListOpenK8sAlerts(ctx context.Context) ([]sqlc.K8sAlert, error)
	InsertK8sAlert(ctx context.Context, arg sqlc.InsertK8sAlertParams) error
	UpdateK8sAlert(ctx context.Context, arg sqlc.UpdateK8sAlertParams) (int64, error)
	DeleteK8sAlert(ctx context.Context, id uuid.UUID) error
	DeleteResolvedK8sAlertsBefore(ctx context.Context, resolvedAt *time.Time) (int64, error)
}

// K8sEvaluatorDeps are the dependencies of the K8sEvaluator.
type K8sEvaluatorDeps struct {
	Store  K8sStore
	Source K8sSource
	// Notify queues notifications (the *Notifier of the server alerts); nil =
	// none are sent.
	Notify Dispatcher
	Log    *slog.Logger
	// PublicURL of the panel for links.
	PublicURL string
	// Location for times in messages (nil = UTC); use the alerts time zone.
	Location *time.Location
	Now      func() time.Time
}

// K8sEvaluator evaluates the Kubernetes rules with the same state machine
// as the server rules:
//
//	(none) --breach--> pending --held for_seconds--> firing --clear--> resolved
//	pending --clear--> (deleted)
//
// A cluster without current data (K8sClusterState.Known false) neither
// opens nor resolves alerts; alerts whose findings were not fully collected
// (K8sClusterState.Incomplete, e.g. while the cluster is unreachable) are
// not resolved either. Alerts of rules removed from or disabled in the
// configuration are closed without notification. It must run in a single
// panel instance (like the server evaluator).
type K8sEvaluator struct {
	cfg         K8sRulesConfig
	d           K8sEvaluatorDeps
	rules       map[string]K8sRule
	lastCleanup time.Time
}

// NewK8sEvaluator validates the configuration.
func NewK8sEvaluator(cfg K8sRulesConfig, d K8sEvaluatorDeps) (*K8sEvaluator, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if d.Store == nil || d.Source == nil || d.Log == nil {
		return nil, errors.New("alerts: k8s evaluator needs store, source and logger")
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Location == nil {
		d.Location = time.UTC
	}
	rules := map[string]K8sRule{}
	for _, r := range cfg.Rules {
		if r.Enabled {
			rules[r.Name] = r
		}
	}
	return &K8sEvaluator{cfg: cfg, d: d, rules: rules}, nil
}

// Run evaluates every evaluation_interval until ctx ends.
func (e *K8sEvaluator) Run(ctx context.Context) {
	if !e.cfg.Enabled {
		return
	}
	t := time.NewTicker(e.cfg.EvaluationInterval.Duration)
	defer t.Stop()
	for {
		if err := e.Evaluate(ctx); err != nil && ctx.Err() == nil {
			e.d.Log.Warn("k8s alert evaluation failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

type k8sSeen struct {
	rule K8sRule
	st   *K8sClusterState
	obs  K8sObservation
}

// Evaluate runs one evaluation round.
func (e *K8sEvaluator) Evaluate(ctx context.Context) error {
	now := e.d.Now().UTC()
	states, err := e.d.Source.K8sClusterStates(ctx)
	if err != nil {
		return err
	}
	open, err := e.d.Store.ListOpenK8sAlerts(ctx)
	if err != nil {
		return err
	}
	byFP := make(map[string]*sqlc.K8sAlert, len(open))
	for i := range open {
		byFP[open[i].Fingerprint] = &open[i]
	}

	known := map[uuid.UUID]*K8sClusterState{}
	seen := map[string]k8sSeen{}
	for i := range states {
		st := &states[i]
		if !st.Known {
			continue
		}
		known[st.ClusterID] = st
		for _, r := range e.cfg.Rules {
			if !r.Enabled || !r.AppliesTo(st.ClusterID) {
				continue
			}
			for _, o := range r.Observe(*st) {
				seen[o.Fingerprint] = k8sSeen{rule: r, st: st, obs: o}
			}
		}
	}

	var errs []error
	// Breaches: new or still open alerts (deterministic order).
	fps := make([]string, 0, len(seen))
	for fp := range seen {
		fps = append(fps, fp)
	}
	slices.Sort(fps)
	for _, fp := range fps {
		s := seen[fp]
		if a := byFP[fp]; a != nil {
			errs = append(errs, e.breach(ctx, s, a, now))
		} else {
			errs = append(errs, e.open(ctx, s, now))
		}
	}
	// Clears.
	for i := range open {
		a := &open[i]
		if _, ok := seen[a.Fingerprint]; ok {
			continue
		}
		r, ruleOK := e.rules[a.Rule]
		if ruleOK && !r.AppliesTo(a.K8sClusterID) {
			ruleOK = false
		}
		st := known[a.K8sClusterID]
		if ruleOK && (st == nil || !st.Evaluated(r.Kind)) {
			continue // no current or complete data: keep
		}
		errs = append(errs, e.clear(ctx, r, ruleOK, st, a, now))
	}

	if now.Sub(e.lastCleanup) >= time.Hour {
		before := now.Add(-e.cfg.ResolvedRetention.Duration)
		if _, err := e.d.Store.DeleteResolvedK8sAlertsBefore(ctx, &before); err != nil {
			errs = append(errs, err)
		} else {
			e.lastCleanup = now
		}
	}
	return errors.Join(errs...)
}

func k8sDetails(o K8sObservation) []byte {
	b, _ := json.Marshal(o.Details)
	if b == nil {
		b = []byte("{}")
	}
	return b
}

func (e *K8sEvaluator) open(ctx context.Context, s k8sSeen, now time.Time) error {
	started := now
	if !s.obs.Since.IsZero() && s.obs.Since.Before(now) {
		started = s.obs.Since.UTC()
	}
	a := sqlc.K8sAlert{ID: uuid.New(), Rule: s.rule.Name, Kind: s.rule.Kind, K8sClusterID: s.st.ClusterID, Object: s.obs.Object,
		Fingerprint: s.obs.Fingerprint, State: StatePending, Severity: s.rule.Severity, StartedAt: started, LastSeenAt: now,
		Value: s.obs.Value, Details: k8sDetails(s.obs)}
	firing := now.Sub(started) >= time.Duration(s.rule.ForSeconds)*time.Second
	if firing {
		a.State, a.FiringAt = StateFiring, &now
	}
	if err := e.d.Store.InsertK8sAlert(ctx, sqlc.InsertK8sAlertParams{ID: a.ID, Rule: a.Rule, Kind: a.Kind, K8sClusterID: a.K8sClusterID,
		Object: a.Object, Fingerprint: a.Fingerprint, State: a.State, Severity: a.Severity, StartedAt: a.StartedAt,
		FiringAt: a.FiringAt, LastSeenAt: a.LastSeenAt, Value: a.Value, Details: a.Details}); err != nil {
		return err
	}
	if firing {
		return e.fire(ctx, s.rule, s.st.ClusterName, &a, MsgFiring, now)
	}
	return nil
}

func (e *K8sEvaluator) breach(ctx context.Context, s k8sSeen, a *sqlc.K8sAlert, now time.Time) error {
	a.LastSeenAt, a.Value, a.Details, a.Severity = now, s.obs.Value, k8sDetails(s.obs), s.rule.Severity
	switch a.State {
	case StatePending:
		if now.Sub(a.StartedAt) >= time.Duration(s.rule.ForSeconds)*time.Second {
			a.State, a.FiringAt = StateFiring, &now
			return e.fire(ctx, s.rule, s.st.ClusterName, a, MsgFiring, now)
		}
	case StateFiring:
		if iv := time.Duration(s.rule.RepeatIntervalSeconds) * time.Second; iv > 0 && a.LastNotifiedAt != nil &&
			now.Sub(*a.LastNotifiedAt) >= iv {
			return e.fire(ctx, s.rule, s.st.ClusterName, a, MsgRepeat, now)
		}
	}
	return e.update(ctx, a)
}

// fire stores the alert with the notification bookkeeping and dispatches it.
func (e *K8sEvaluator) fire(ctx context.Context, r K8sRule, cluster string, a *sqlc.K8sAlert, kind string, now time.Time) error {
	notify := e.d.Notify != nil && len(r.ChannelIDs) > 0
	if notify {
		a.LastNotifiedAt = &now
		a.NotifyCount++
	}
	if err := e.update(ctx, a); err != nil {
		return err
	}
	if notify {
		e.d.Notify.Dispatch(Notification{AlertID: a.ID, ChannelIDs: slices.Clone(r.ChannelIDs), Data: e.templateData(r, cluster, a, kind, now)})
	}
	return nil
}

func (e *K8sEvaluator) clear(ctx context.Context, r K8sRule, ruleOK bool, st *K8sClusterState, a *sqlc.K8sAlert, now time.Time) error {
	if a.State == StatePending {
		return e.d.Store.DeleteK8sAlert(ctx, a.ID)
	}
	a.State, a.ResolvedAt = StateResolved, &now
	if !ruleOK || !r.SendResolved || e.d.Notify == nil || len(r.ChannelIDs) == 0 {
		return e.update(ctx, a)
	}
	a.LastNotifiedAt = &now
	a.NotifyCount++
	if err := e.update(ctx, a); err != nil {
		return err
	}
	e.d.Notify.Dispatch(Notification{AlertID: a.ID, ChannelIDs: slices.Clone(r.ChannelIDs), Data: e.templateData(r, st.ClusterName, a, MsgResolved, now)})
	return nil
}

func (e *K8sEvaluator) update(ctx context.Context, a *sqlc.K8sAlert) error {
	_, err := e.d.Store.UpdateK8sAlert(ctx, sqlc.UpdateK8sAlertParams{State: a.State, Severity: a.Severity, FiringAt: a.FiringAt,
		ResolvedAt: a.ResolvedAt, LastSeenAt: a.LastSeenAt, LastNotifiedAt: a.LastNotifiedAt, NotifyCount: a.NotifyCount,
		Value: a.Value, Details: a.Details, ID: a.ID})
	return err
}

// templateData fills the notification templates: the cluster is shown as
// "Server", the object (node, namespace/pod, ...) as Mountpoint-free detail.
func (e *K8sEvaluator) templateData(r K8sRule, cluster string, a *sqlc.K8sAlert, kind string, now time.Time) TemplateData {
	details := map[string]string{}
	_ = json.Unmarshal(a.Details, &details)
	if a.Object != "" {
		details["object"] = a.Object
	}
	d := TemplateData{Status: kind, StatusText: statusText[kind], Rule: r.Name, Severity: r.Severity,
		SeverityText: severityText[r.Severity], Server: cluster, ServerID: a.K8sClusterID.String(),
		Condition: describeK8sRule(r), Details: details, StartedAt: formatTime(a.StartedAt, e.d.Location),
		Link: K8sClusterLink(e.d.PublicURL, a.K8sClusterID)}
	if a.Object != "" {
		d.Description = a.Object
	}
	switch r.Kind {
	case K8sKindCertExpiry:
		d.Metric, d.Value, d.Threshold, d.Unit = "Tage bis Ablauf", formatNumber(a.Value, 0), strconv.Itoa(r.DaysLeft), "Tage"
	case K8sKindPodCrashLoop:
		d.Metric, d.Value = "Neustarts", formatNumber(a.Value, 0)
	}
	if a.ResolvedAt != nil {
		d.ResolvedAt = formatTime(*a.ResolvedAt, e.d.Location)
		d.Duration = formatDuration(a.ResolvedAt.Sub(a.StartedAt))
	} else {
		d.Duration = formatDuration(now.Sub(a.StartedAt))
	}
	return d
}

// K8sClusterLink returns the panel URL of a Kubernetes cluster.
func K8sClusterLink(publicURL string, id uuid.UUID) string {
	if publicURL == "" {
		return ""
	}
	return publicURL + "/kubernetes/" + id.String()
}
