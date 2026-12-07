package backups

import (
	"fmt"
	"sort"
	"time"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// SnapshotTime is the input of ApplyRetention.
type SnapshotTime struct {
	ID   string
	Time time.Time
}

// ApplyRetention decides which snapshots to keep (same semantics as restic
// forget): the newest keep_last snapshots, then for each of daily, weekly
// (ISO week), monthly and yearly buckets the newest snapshot of the newest
// keep_* buckets. Times are compared in UTC. Returned slices are newest
// first.
func ApplyRetention(snaps []SnapshotTime, r *agentv1.BackupRetention) (keep, remove []SnapshotTime) {
	s := append([]SnapshotTime(nil), snaps...)
	sort.SliceStable(s, func(i, j int) bool { return s[i].Time.After(s[j].Time) })
	kept := make([]bool, len(s))
	for i := 0; i < len(s) && i < int(r.GetKeepLast()); i++ {
		kept[i] = true
	}
	bucket := func(n uint32, key func(time.Time) string) {
		if n == 0 {
			return
		}
		seen := map[string]bool{}
		for i, x := range s {
			k := key(x.Time.UTC())
			if seen[k] {
				continue
			}
			seen[k] = true
			kept[i] = true
			if uint32(len(seen)) >= n {
				return
			}
		}
	}
	bucket(r.GetKeepDaily(), func(t time.Time) string { return t.Format("2006-01-02") })
	bucket(r.GetKeepWeekly(), func(t time.Time) string { y, w := t.ISOWeek(); return fmt.Sprintf("%d-%02d", y, w) })
	bucket(r.GetKeepMonthly(), func(t time.Time) string { return t.Format("2006-01") })
	bucket(r.GetKeepYearly(), func(t time.Time) string { return t.Format("2006") })
	for i, x := range s {
		if kept[i] {
			keep = append(keep, x)
		} else {
			remove = append(remove, x)
		}
	}
	return keep, remove
}
