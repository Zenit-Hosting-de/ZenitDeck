// Package systemd lists, inspects and controls systemd units over D-Bus
// (github.com/coreos/go-systemd, pure Go, no cgo).
//
// All unit names and filters must be validated with ValidateUnitName,
// ValidatePatterns and ValidateStates before they are passed in; the Manager
// re-validates them anyway (defense in depth).
package systemd

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-systemd/v22/dbus"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Bus is the subset of *dbus.Conn used by the Manager. Tests use a fake.
type Bus interface {
	Connected() bool
	Close()
	ListUnitsByPatternsContext(ctx context.Context, states []string, patterns []string) ([]dbus.UnitStatus, error)
	ListUnitFilesByPatternsContext(ctx context.Context, states []string, patterns []string) ([]dbus.UnitFile, error)
	GetUnitPropertiesContext(ctx context.Context, unit string) (map[string]any, error)
	GetUnitTypePropertiesContext(ctx context.Context, unit string, unitType string) (map[string]any, error)
	StartUnitContext(ctx context.Context, name string, mode string, ch chan<- string) (int, error)
	StopUnitContext(ctx context.Context, name string, mode string, ch chan<- string) (int, error)
	RestartUnitContext(ctx context.Context, name string, mode string, ch chan<- string) (int, error)
	ReloadUnitContext(ctx context.Context, name string, mode string, ch chan<- string) (int, error)
	EnableUnitFilesContext(ctx context.Context, files []string, runtime bool, force bool) (bool, []dbus.EnableUnitFileChange, error)
	DisableUnitFilesContext(ctx context.Context, files []string, runtime bool) ([]dbus.DisableUnitFileChange, error)
	ReloadContext(ctx context.Context) error
}

// Dialer opens a Bus connection.
type Dialer func(ctx context.Context) (Bus, error)

// SystemDialer connects to the system bus (falls back to the private systemd
// socket when running as root without a bus daemon).
func SystemDialer(ctx context.Context) (Bus, error) {
	c, err := dbus.NewWithContext(ctx)
	if err != nil {
		return nil, err
	}
	return c, nil
}

// Errors.
var (
	ErrProtected = errors.New("unit is protected by the local agent configuration")
	// ErrUnresolved: the names (id and aliases) of a unit could not be read
	// before a stop, restart or disable, so the protected unit check cannot
	// be applied; the operation is refused (fail closed).
	ErrUnresolved = errors.New("unit names could not be resolved for the protected unit check")
	ErrJobFailed  = errors.New("systemd job did not complete")
)

// Manager implements the service operations.
type Manager struct {
	cfg  Config
	dial Dialer

	mu        sync.Mutex
	bus       Bus
	busCancel context.CancelFunc
}

// New returns a Manager. A nil dialer uses SystemDialer. cfg gets defaults
// applied and is validated.
func New(cfg Config, dial Dialer) (*Manager, error) {
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if dial == nil {
		dial = SystemDialer
	}
	return &Manager{cfg: cfg, dial: dial}, nil
}

// Close closes the bus connection, if any.
func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.bus != nil {
		m.bus.Close()
		m.bus = nil
	}
	if m.busCancel != nil {
		m.busCancel()
		m.busCancel = nil
	}
}

func (m *Manager) callContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, m.cfg.jobTimeout())
}

// conn returns a connected bus, (re)dialing lazily.
func (m *Manager) conn(ctx context.Context) (Bus, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("connect to systemd: %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.bus != nil && m.bus.Connected() {
		return m.bus, nil
	}
	if m.bus != nil {
		m.bus.Close()
		m.bus = nil
	}
	if m.busCancel != nil {
		m.busCancel()
		m.busCancel = nil
	}
	// godbus closes a connection when the context passed to NewWithContext is
	// canceled, so bind the cached bus to a manager-owned context and forward
	// ctx cancellation only while dialing.
	dialCtx, dialCancel := context.WithCancel(context.Background())
	stop := context.AfterFunc(ctx, dialCancel)
	b, err := m.dial(dialCtx)
	if !stop() {
		if b != nil {
			b.Close()
		}
		dialCancel()
		if ctx.Err() != nil {
			return nil, fmt.Errorf("connect to systemd: %w", ctx.Err())
		}
		if err != nil {
			return nil, fmt.Errorf("connect to systemd: %w", err)
		}
		return nil, fmt.Errorf("connect to systemd: %w", context.Canceled)
	}
	if err != nil {
		dialCancel()
		return nil, fmt.Errorf("connect to systemd: %w", err)
	}
	m.bus = b
	m.busCancel = dialCancel
	return b, nil
}

// CheckOperation reports whether op on unit is allowed by the local
// configuration (protected units). It has no side effects and is used by the
// action handler's Validate step.
func (m *Manager) CheckOperation(unit string, op agentv1.UnitOperation) error {
	if err := ValidateUnitName(unit); err != nil {
		return err
	}
	switch op {
	case agentv1.UnitOperation_UNIT_OPERATION_START, agentv1.UnitOperation_UNIT_OPERATION_RELOAD,
		agentv1.UnitOperation_UNIT_OPERATION_ENABLE, agentv1.UnitOperation_UNIT_OPERATION_STOP,
		agentv1.UnitOperation_UNIT_OPERATION_RESTART, agentv1.UnitOperation_UNIT_OPERATION_DISABLE:
		opn := strings.ToLower(strings.TrimPrefix(op.String(), "UNIT_OPERATION_"))
		if IsBlockedTarget(unit) {
			return fmt.Errorf("%s %s: %w", opn, unit, ErrProtected)
		}
		// Plain name check only; aliases are resolved by ControlUnit.
		if protectedOp(op) && m.Protected(unit) {
			return fmt.Errorf("%s %s: %w", opn, unit, ErrProtected)
		}
		return nil
	}
	return fmt.Errorf("unsupported operation %v", op)
}

// Protected reports whether unit is a blocked target or in the protected list
// (plain name comparison; ControlUnit additionally checks the unit's id and
// aliases).
func (m *Manager) Protected(unit string) bool {
	if IsBlockedTarget(unit) {
		return true
	}
	for _, p := range m.cfg.ProtectedUnits {
		if p == unit {
			return true
		}
	}
	return false
}

// protectedOp reports whether op is refused for protected units.
func protectedOp(op agentv1.UnitOperation) bool {
	switch op {
	case agentv1.UnitOperation_UNIT_OPERATION_STOP, agentv1.UnitOperation_UNIT_OPERATION_RESTART,
		agentv1.UnitOperation_UNIT_OPERATION_DISABLE:
		return true
	}
	return false
}

// unitNames returns the requested name plus the unit's Id and Names
// properties (systemd resolves aliases such as sshd.service -> ssh.service
// in StopUnit/RestartUnit/DisableUnitFiles, so every name must be checked).
func unitNames(unit string, props map[string]any) []string {
	names := []string{unit}
	if id := str(props["Id"]); id != "" {
		names = append(names, id)
	}
	if ns, ok := props["Names"].([]string); ok {
		names = append(names, ns...)
	}
	return names
}

// protectedName returns the first protected name among names, if any.
func (m *Manager) protectedName(names []string) (string, bool) {
	for _, n := range names {
		if m.Protected(n) {
			return n, true
		}
	}
	return "", false
}

// checkResolved enforces protected_units and blocked target protection on the
// canonical unit: it reads the unit's Id and Names over D-Bus and refuses op
// when any of them is blocked or protected, or when the names cannot be read.
func (m *Manager) checkResolved(ctx context.Context, bus Bus, unit string, op agentv1.UnitOperation) error {
	checkProtected := protectedOp(op) && len(m.cfg.ProtectedUnits) > 0
	checkTarget := isTargetOrServiceUnit(unit)
	if !checkProtected && !checkTarget {
		return nil
	}
	opn := strings.ToLower(strings.TrimPrefix(op.String(), "UNIT_OPERATION_"))
	props, err := bus.GetUnitPropertiesContext(ctx, unit)
	if err != nil {
		return fmt.Errorf("%s %s: %w: %w", opn, unit, ErrUnresolved, err)
	}
	names := unitNames(unit, props)
	for _, n := range names {
		if IsBlockedTarget(n) {
			if n == unit {
				return fmt.Errorf("%s %s: %w", opn, unit, ErrProtected)
			}
			return fmt.Errorf("%s %s (alias of protected %s): %w", opn, unit, n, ErrProtected)
		}
	}
	if checkProtected {
		if name, ok := m.protectedName(names); ok {
			if name == unit {
				return fmt.Errorf("%s %s: %w", opn, unit, ErrProtected)
			}
			return fmt.Errorf("%s %s (alias of protected %s): %w", opn, unit, name, ErrProtected)
		}
	}
	return nil
}

// ListUnits returns the loaded units matching patterns and states, restricted
// to AllowedSuffixes and sorted by name. Empty patterns mean all allowed types.
func (m *Manager) ListUnits(ctx context.Context, patterns, states []string) ([]*agentv1.Unit, error) {
	if err := ValidatePatterns(patterns); err != nil {
		return nil, err
	}
	if err := ValidateStates(states); err != nil {
		return nil, err
	}
	if len(patterns) == 0 {
		for _, s := range AllowedSuffixes {
			patterns = append(patterns, "*"+s)
		}
	}
	callCtx, cancel := m.callContext(ctx)
	defer cancel()
	bus, err := m.conn(callCtx)
	if err != nil {
		return nil, err
	}
	units, err := bus.ListUnitsByPatternsContext(callCtx, states, patterns)
	if err != nil {
		return nil, fmt.Errorf("list units: %w", err)
	}
	// Unit file states (enabled/disabled/...) come from a separate call;
	// failures here only leave the field empty unless the context ended.
	fileStates := map[string]string{}
	if files, err := bus.ListUnitFilesByPatternsContext(callCtx, nil, patterns); err == nil {
		for _, f := range files {
			fileStates[path.Base(f.Path)] = f.Type
		}
	} else if callCtx.Err() != nil {
		return nil, fmt.Errorf("list unit files: %w", callCtx.Err())
	}
	out := make([]*agentv1.Unit, 0, len(units))
	for _, u := range units {
		if !HasAllowedSuffix(u.Name) || ValidateUnitName(u.Name) != nil {
			continue
		}
		out = append(out, &agentv1.Unit{
			Name:          u.Name,
			Description:   u.Description,
			LoadState:     u.LoadState,
			ActiveState:   u.ActiveState,
			SubState:      u.SubState,
			UnitFileState: fileStates[u.Name],
			Protected:     m.Protected(u.Name),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// cgroupTypes are unit types that carry MainPID/NRestarts/accounting
// properties on their type interface.
var cgroupTypes = map[string]string{".service": "Service", ".socket": "Socket", ".mount": "Mount"}

// UnitStatus returns details of a single unit.
func (m *Manager) UnitStatus(ctx context.Context, unit string) (*agentv1.Unit, error) {
	if err := ValidateUnitName(unit); err != nil {
		return nil, err
	}
	callCtx, cancel := m.callContext(ctx)
	defer cancel()
	bus, err := m.conn(callCtx)
	if err != nil {
		return nil, err
	}
	props, err := bus.GetUnitPropertiesContext(callCtx, unit)
	if err != nil {
		return nil, fmt.Errorf("unit properties: %w", err)
	}
	u := &agentv1.Unit{
		Name:          unit,
		Description:   str(props["Description"]),
		LoadState:     str(props["LoadState"]),
		ActiveState:   str(props["ActiveState"]),
		SubState:      str(props["SubState"]),
		UnitFileState: str(props["UnitFileState"]),
	}
	if id := str(props["Id"]); id != "" && ValidateUnitName(id) == nil {
		u.Name = id
	}
	_, u.Protected = m.protectedName(unitNames(unit, props))
	ts := u64(props["StateChangeTimestamp"])
	if ts == 0 {
		ts = u64(props["ActiveEnterTimestamp"])
	}
	if ts != 0 && ts != math.MaxUint64 {
		u.Since = timestamppb.New(time.UnixMicro(int64(ts)))
	}
	if typ, ok := cgroupTypes[path.Ext(unit)]; ok && u.LoadState == "loaded" {
		tp, err := bus.GetUnitTypePropertiesContext(callCtx, unit, typ)
		if err != nil {
			return nil, fmt.Errorf("%s properties: %w", strings.ToLower(typ), err)
		}
		if pid := u64(tp["MainPID"]); pid <= math.MaxUint32 {
			u.MainPid = uint32(pid)
		}
		if r := u64(tp["NRestarts"]); r <= math.MaxUint32 {
			u.Restarts = uint32(r)
		}
		if v, ok := known(tp["MemoryCurrent"]); ok {
			u.MemoryBytes = &v
		}
		if v, ok := known(tp["CPUUsageNSec"]); ok {
			u.CpuNsec = &v
		}
	}
	return u, nil
}

// ControlUnit runs op on unit and returns the unit status afterwards.
// start/stop/restart/reload use job mode "replace" and wait for the job
// result (bounded by job_timeout_seconds); enable/disable change the unit
// file links and reload the systemd manager configuration.
func (m *Manager) ControlUnit(ctx context.Context, unit string, op agentv1.UnitOperation) (*agentv1.Unit, error) {
	if err := m.CheckOperation(unit, op); err != nil {
		return nil, err
	}
	callCtx, cancel := m.callContext(ctx)
	defer cancel()
	bus, err := m.conn(callCtx)
	if err != nil {
		return nil, err
	}
	if err := m.checkResolved(callCtx, bus, unit, op); err != nil {
		return nil, err
	}
	var job func(context.Context, string, string, chan<- string) (int, error)
	switch op {
	case agentv1.UnitOperation_UNIT_OPERATION_START:
		job = bus.StartUnitContext
	case agentv1.UnitOperation_UNIT_OPERATION_STOP:
		job = bus.StopUnitContext
	case agentv1.UnitOperation_UNIT_OPERATION_RESTART:
		job = bus.RestartUnitContext
	case agentv1.UnitOperation_UNIT_OPERATION_RELOAD:
		job = bus.ReloadUnitContext
	case agentv1.UnitOperation_UNIT_OPERATION_ENABLE:
		if _, _, err := bus.EnableUnitFilesContext(callCtx, []string{unit}, false, false); err != nil {
			return nil, fmt.Errorf("enable %s: %w", unit, err)
		}
		if err := bus.ReloadContext(callCtx); err != nil {
			return nil, fmt.Errorf("daemon-reload: %w", err)
		}
	case agentv1.UnitOperation_UNIT_OPERATION_DISABLE:
		if _, err := bus.DisableUnitFilesContext(callCtx, []string{unit}, false); err != nil {
			return nil, fmt.Errorf("disable %s: %w", unit, err)
		}
		if err := bus.ReloadContext(callCtx); err != nil {
			return nil, fmt.Errorf("daemon-reload: %w", err)
		}
	}
	if job != nil {
		if err := m.runJob(ctx, job, unit); err != nil {
			return nil, err
		}
	}
	return m.UnitStatus(ctx, unit)
}

func (m *Manager) runJob(ctx context.Context, job func(context.Context, string, string, chan<- string) (int, error), unit string) error {
	ctx, cancel := m.callContext(ctx)
	defer cancel()
	ch := make(chan string, 1)
	if _, err := job(ctx, unit, "replace", ch); err != nil {
		return fmt.Errorf("%s: %w", unit, err)
	}
	select {
	case res := <-ch:
		if res != "done" {
			return fmt.Errorf("%s: %w (result %q)", unit, ErrJobFailed, res)
		}
		return nil
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("%s: %w (timeout after %s, job keeps running)", unit, ErrJobFailed, m.cfg.jobTimeout())
		}
		return ctx.Err()
	}
}

// UnitEventKind is the kind of a UnitEvent; the values are the agent event
// kinds the panel alert evaluator matches.
type UnitEventKind string

// Kinds of UnitEvent.
const (
	UnitFailed    UnitEventKind = "unit_failed"
	UnitRecovered UnitEventKind = "unit_recovered"
)

// UnitEvent is reported by WatchFailed when a unit enters the failed state
// (UnitFailed) or leaves it again after its failure was reported
// (UnitRecovered).
type UnitEvent struct {
	Kind        UnitEventKind
	Unit        string
	Description string
	SubState    string
	Time        time.Time
}

// ReportFunc delivers a UnitEvent; it returns false when the event could not
// be delivered (panel unreachable), so WatchFailed retries it on the next
// poll.
type ReportFunc func(ctx context.Context, ev UnitEvent) bool

// failedTracker remembers the units whose failure was delivered. It only
// changes on successful delivery, so an undelivered unit_failed or
// unit_recovered is sent again on the next poll as long as the state still
// differs from what the panel was told.
type failedTracker struct {
	reported map[string]UnitEvent
}

func newFailedTracker() *failedTracker {
	return &failedTracker{reported: map[string]UnitEvent{}}
}

// pollFailed lists the failed units once and reports every difference to
// the tracker. A unit that recovers before its failure was delivered is not
// reported at all.
func (m *Manager) pollFailed(ctx context.Context, tr *failedTracker, report ReportFunc) error {
	units, err := m.ListUnits(ctx, nil, []string{"failed"})
	if err != nil {
		return err
	}
	now := time.Now()
	failed := make(map[string]bool, len(units))
	for _, u := range units {
		failed[u.Name] = true
		if _, ok := tr.reported[u.Name]; ok {
			continue
		}
		ev := UnitEvent{Kind: UnitFailed, Unit: u.Name, Description: u.Description, SubState: u.SubState, Time: now}
		if report(ctx, ev) {
			tr.reported[u.Name] = ev
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	names := make([]string, 0, len(tr.reported))
	for name := range tr.reported {
		if !failed[name] {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		prev := tr.reported[name]
		ev := UnitEvent{Kind: UnitRecovered, Unit: name, Description: prev.Description, Time: now}
		if report(ctx, ev) {
			delete(tr.reported, name)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return nil
}

// WatchFailed polls the failed units every failed_poll_seconds until ctx
// ends and reports each unit that entered the failed state (units already
// failed at start once as well) and each reported unit that left it again.
// Events that report could not deliver are retried on the next poll; list
// errors are retried on the next poll, too.
func (m *Manager) WatchFailed(ctx context.Context, report ReportFunc) {
	interval := time.Duration(m.cfg.FailedPollSeconds) * time.Second
	tr := newFailedTracker()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		_ = m.pollFailed(ctx, tr, report) // errors: retried on the next poll
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func u64(v any) uint64 {
	switch n := v.(type) {
	case uint64:
		return n
	case uint32:
		return uint64(n)
	case int64:
		if n > 0 {
			return uint64(n)
		}
	case int32:
		if n > 0 {
			return uint64(n)
		}
	}
	return 0
}

// known returns v unless systemd reports it as unset ((uint64)-1) or it is missing.
func known(v any) (uint64, bool) {
	n, ok := v.(uint64)
	if !ok || n == math.MaxUint64 {
		return 0, false
	}
	return n, true
}
