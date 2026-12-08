package clustertools

import (
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/proto"
)

func addClusterFixtures(f *testing.F) {
	files, _ := filepath.Glob(filepath.Join("testdata", "*"))
	for _, p := range files {
		if b, err := os.ReadFile(p); err == nil {
			f.Add(b)
		}
	}
}

// FuzzClusterParsers runs the cluster tool output parsers (pvecm, redis
// sentinel, patroni, ceph) on arbitrary input. Their results go into proto
// messages and must be marshalable after the transport-level UTF-8 fix-up;
// here they must at least not panic.
func FuzzClusterParsers(f *testing.F) {
	addClusterFixtures(f)
	f.Add([]byte("name\nmymaster\nip\n10.0.0.1\nport\n6379\nflags\nmaster,s_down\n"))
	f.Add([]byte("Membership information\n----\n    Nodeid      Votes Name\n0x00000001          1 10.0.0.1 (local)\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		out := string(data)
		if st, err := ParsePvecmStatus(out); err == nil {
			if st.GetTolerableVoteLoss() > st.GetTotalVotes() {
				t.Fatalf("tolerable loss %d > total %d", st.GetTolerableVoteLoss(), st.GetTotalVotes())
			}
			_, _ = proto.Marshal(st)
		}
		_, _ = ParseSentinelMasters(out)
		_, _ = ParsePatroniCluster(data)
		_, _ = ParseCephStatus(data)
		_, _ = ParseCephOsdTree(data)
		_ = ParseSafeToDestroy(1, RunResult{Stdout: data, ExitCode: 1})
		_ = ParseSafeToDestroy(1, RunResult{Stdout: data})
	})
}
