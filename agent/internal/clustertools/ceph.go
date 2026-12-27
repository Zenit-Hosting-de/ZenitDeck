package clustertools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// cephArgs returns the base arguments plus args.
func (s *Service) ceph(args ...string) Cmd {
	var base []string
	if s.cfg.Ceph.ConfPath != "" {
		base = append(base, "--conf", s.cfg.Ceph.ConfPath)
	}
	if s.cfg.Ceph.ClientID != "" {
		base = append(base, "--id", s.cfg.Ceph.ClientID)
	}
	return Cmd{Path: s.cfg.Ceph.CephPath, Args: append(base, args...)}
}

func osdID(id uint32) string { return strconv.FormatUint(uint64(id), 10) }

type cephOsdMap struct {
	NumOsds   uint32 `json:"num_osds"`
	NumUpOsds uint32 `json:"num_up_osds"`
	NumInOsds uint32 `json:"num_in_osds"`
	// Before Octopus the map was nested once more.
	OsdMap *cephOsdMap `json:"osdmap"`
}

type cephStatusJSON struct {
	Fsid   string `json:"fsid"`
	Health struct {
		Status string `json:"status"`
		Checks map[string]struct {
			Severity string `json:"severity"`
			Summary  struct {
				Message string `json:"message"`
			} `json:"summary"`
			Muted bool `json:"muted"`
		} `json:"checks"`
	} `json:"health"`
	QuorumNames []string `json:"quorum_names"`
	MonMap      struct {
		NumMons uint32 `json:"num_mons"`
		Mons    []any  `json:"mons"`
	} `json:"monmap"`
	OsdMap cephOsdMap `json:"osdmap"`
	PgMap  struct {
		PgsByState []struct {
			StateName string `json:"state_name"`
			Count     uint32 `json:"count"`
		} `json:"pgs_by_state"`
		NumPgs     uint32 `json:"num_pgs"`
		NumPools   uint32 `json:"num_pools"`
		NumObjects uint64 `json:"num_objects"`
		DataBytes  uint64 `json:"data_bytes"`
		BytesUsed  uint64 `json:"bytes_used"`
		BytesAvail uint64 `json:"bytes_avail"`
		BytesTotal uint64 `json:"bytes_total"`
	} `json:"pgmap"`
	MgrMap struct {
		Available bool `json:"available"`
	} `json:"mgrmap"`
}

// ParseCephStatus parses "ceph status --format json".
func ParseCephStatus(data []byte) (*agentv1.CephClusterStatus, error) {
	var j cephStatusJSON
	if err := json.Unmarshal(data, &j); err != nil {
		return nil, fmt.Errorf("parse ceph status: %w", err)
	}
	if j.Fsid == "" || j.Health.Status == "" {
		return nil, errors.New("parse ceph status: fsid or health missing")
	}
	osd := j.OsdMap
	if osd.OsdMap != nil {
		osd = *osd.OsdMap
	}
	st := &agentv1.CephClusterStatus{
		Fsid: j.Fsid, Health: j.Health.Status, QuorumNames: j.QuorumNames,
		NumMons: j.MonMap.NumMons, NumOsds: osd.NumOsds, NumUpOsds: osd.NumUpOsds, NumInOsds: osd.NumInOsds,
		NumPgs: j.PgMap.NumPgs, NumPools: j.PgMap.NumPools, NumObjects: j.PgMap.NumObjects,
		DataBytes: j.PgMap.DataBytes, BytesUsed: j.PgMap.BytesUsed, BytesAvail: j.PgMap.BytesAvail,
		BytesTotal: j.PgMap.BytesTotal, MgrAvailable: j.MgrMap.Available,
	}
	if st.NumMons == 0 {
		st.NumMons = uint32(len(j.MonMap.Mons))
	}
	for code, c := range j.Health.Checks {
		st.Checks = append(st.Checks, &agentv1.CephHealthCheck{Code: code, Severity: c.Severity, Summary: c.Summary.Message, Muted: c.Muted})
	}
	sort.Slice(st.Checks, func(a, b int) bool { return st.Checks[a].Code < st.Checks[b].Code })
	for _, p := range j.PgMap.PgsByState {
		st.PgStates = append(st.PgStates, &agentv1.CephPgStateCount{State: p.StateName, Count: p.Count})
	}
	return st, nil
}

type cephTreeJSON struct {
	Nodes []struct {
		ID              int64   `json:"id"`
		Name            string  `json:"name"`
		Type            string  `json:"type"`
		Children        []int64 `json:"children"`
		DeviceClass     string  `json:"device_class"`
		Status          string  `json:"status"`
		Reweight        float64 `json:"reweight"`
		CrushWeight     float64 `json:"crush_weight"`
		PrimaryAffinity float64 `json:"primary_affinity"`
	} `json:"nodes"`
	Stray []struct {
		ID              int64   `json:"id"`
		Name            string  `json:"name"`
		Status          string  `json:"status"`
		Reweight        float64 `json:"reweight"`
		CrushWeight     float64 `json:"crush_weight"`
		PrimaryAffinity float64 `json:"primary_affinity"`
	} `json:"stray"`
}

// ParseCephOsdTree parses "ceph osd tree --format json".
func ParseCephOsdTree(data []byte) (*agentv1.CephOsdTree, error) {
	var j cephTreeJSON
	if err := json.Unmarshal(data, &j); err != nil {
		return nil, fmt.Errorf("parse ceph osd tree: %w", err)
	}
	if j.Nodes == nil {
		return nil, errors.New("parse ceph osd tree: nodes missing")
	}
	hostOf := map[int64]string{}
	for _, n := range j.Nodes {
		if n.Type == "host" {
			for _, c := range n.Children {
				hostOf[c] = n.Name
			}
		}
	}
	norm := func(status string) string {
		if status == "up" {
			return "up"
		}
		return "down"
	}
	out := &agentv1.CephOsdTree{}
	for _, n := range j.Nodes {
		if n.Type != "osd" || n.ID < 0 || n.ID > maxOsdIDLimit {
			continue
		}
		out.Osds = append(out.Osds, &agentv1.CephOsd{
			Id: uint32(n.ID), Name: n.Name, Host: hostOf[n.ID], DeviceClass: n.DeviceClass,
			Status: norm(n.Status), In: n.Reweight > 0, Reweight: n.Reweight,
			CrushWeight: n.CrushWeight, PrimaryAffinity: n.PrimaryAffinity,
		})
	}
	for _, n := range j.Stray {
		if n.ID < 0 || n.ID > maxOsdIDLimit {
			continue
		}
		out.Osds = append(out.Osds, &agentv1.CephOsd{
			Id: uint32(n.ID), Name: n.Name, Status: norm(n.Status), In: n.Reweight > 0,
			Reweight: n.Reweight, CrushWeight: n.CrushWeight, PrimaryAffinity: n.PrimaryAffinity,
		})
	}
	sort.Slice(out.Osds, func(a, b int) bool { return out.Osds[a].Id < out.Osds[b].Id })
	return out, nil
}

type safeToDestroyJSON struct {
	SafeToDestroy []int64 `json:"safe_to_destroy"`
	Active        []int64 `json:"active"`
	MissingStats  []int64 `json:"missing_stats"`
	StoredPgs     []int64 `json:"stored_pgs"`
}

// ParseSafeToDestroy interprets "ceph osd safe-to-destroy <id> --format json"
// (ceph exits non-zero, e.g. EBUSY, when the OSD is not safe).
func ParseSafeToDestroy(id uint32, r RunResult) *agentv1.CephOsdSafety {
	out := &agentv1.CephOsdSafety{Id: id}
	var j safeToDestroyJSON
	parsed := json.Unmarshal(r.Stdout, &j) == nil
	if parsed && r.ExitCode == 0 && slices.Contains(j.SafeToDestroy, int64(id)) {
		out.SafeToDestroy = true
		return out
	}
	var reasons []string
	if parsed {
		if slices.Contains(j.Active, int64(id)) {
			reasons = append(reasons, "placement groups are still active on the OSD")
		}
		if slices.Contains(j.StoredPgs, int64(id)) {
			reasons = append(reasons, "the OSD still stores placement groups")
		}
		if slices.Contains(j.MissingStats, int64(id)) {
			reasons = append(reasons, "statistics of the OSD are missing")
		}
	}
	if e := strings.TrimSpace(string(r.Stderr)); e != "" {
		reasons = append(reasons, lastLine(RunResult{Stderr: r.Stderr}))
	}
	if len(reasons) == 0 {
		reasons = append(reasons, "ceph did not report the OSD as safe to destroy")
	}
	out.Reason = strings.Join(reasons, "; ")
	return out
}

// CephStatus returns the cluster status.
func (s *Service) CephStatus(ctx context.Context) (*agentv1.CephClusterStatus, error) {
	res, err := s.runOK(ctx, s.cfg.timeout(), s.ceph("status", "--format", "json"))
	if err != nil {
		return nil, err
	}
	return ParseCephStatus(res.Stdout)
}

// CephOsdList returns the OSD tree.
func (s *Service) CephOsdList(ctx context.Context) (*agentv1.CephOsdTree, error) {
	res, err := s.runOK(ctx, s.cfg.timeout(), s.ceph("osd", "tree", "--format", "json"))
	if err != nil {
		return nil, err
	}
	return ParseCephOsdTree(res.Stdout)
}

// CephOsdMark marks an OSD out (in = false) or in.
func (s *Service) CephOsdMark(ctx context.Context, id uint32, in bool) (*agentv1.ClusterToolCommandResult, error) {
	unlock, err := acquire(ctx, s.cephMu)
	if err != nil {
		return nil, err
	}
	defer unlock()
	verb := "out"
	if in {
		verb = "in"
	}
	res, err := s.runOK(ctx, s.cfg.timeout(), s.ceph("osd", verb, osdID(id)))
	if err != nil {
		return nil, err
	}
	return s.cmdResult("ceph", "osd "+verb, res), nil
}

// CephOsdSafeToDestroy checks whether an OSD can be destroyed without
// reducing data durability.
func (s *Service) CephOsdSafeToDestroy(ctx context.Context, id uint32) (*agentv1.CephOsdSafety, error) {
	res, err := s.run(ctx, s.cfg.timeout(), s.ceph("osd", "safe-to-destroy", osdID(id), "--format", "json"))
	if err != nil {
		return nil, err
	}
	return ParseSafeToDestroy(id, res), nil
}

// CephOsdPurge removes an OSD after checking that it exists, is down and
// out and is safe to destroy.
func (s *Service) CephOsdPurge(ctx context.Context, op *agentv1.CephOsdPurge, progress func(string)) (*agentv1.ClusterToolCommandResult, error) {
	id := op.GetId()
	if op.GetConfirm() != osdName(id) {
		return nil, fmt.Errorf("confirmation does not match %q", osdName(id))
	}
	unlock, err := acquire(ctx, s.cephMu)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if op.GetStopDaemon() {
		unit := strings.ReplaceAll(s.cfg.Ceph.OsdUnitTemplate, "{id}", osdID(id))
		progress("stopping " + unit)
		if _, err := s.runOK(ctx, s.cfg.timeout(), Cmd{Path: s.cfg.SystemctlPath, Args: []string{"stop", unit}}); err != nil {
			return nil, err
		}
	}
	tree, err := s.CephOsdList(ctx)
	if err != nil {
		return nil, err
	}
	if err := CheckPurge(tree, id); err != nil {
		return nil, err
	}
	progress("checking safe-to-destroy for " + osdName(id))
	safety, err := s.CephOsdSafeToDestroy(ctx, id)
	if err != nil {
		return nil, err
	}
	if !safety.GetSafeToDestroy() {
		return nil, fmt.Errorf("%s is not safe to destroy: %s", osdName(id), safety.GetReason())
	}
	progress("purging " + osdName(id))
	res, err := s.runOK(ctx, s.cfg.timeout(), s.ceph("osd", "purge", osdID(id), "--yes-i-really-mean-it"))
	if err != nil {
		return nil, err
	}
	return s.cmdResult("ceph", "osd purge", res), nil
}

// CheckPurge checks that the OSD exists and is down and out.
func CheckPurge(tree *agentv1.CephOsdTree, id uint32) error {
	for _, o := range tree.GetOsds() {
		if o.GetId() != id {
			continue
		}
		if o.GetStatus() == "up" {
			return fmt.Errorf("%s is up; stop the OSD daemon first", osdName(id))
		}
		if o.GetIn() {
			return fmt.Errorf("%s is still in; mark it out and wait for the data migration first", osdName(id))
		}
		return nil
	}
	return fmt.Errorf("%s does not exist", osdName(id))
}
