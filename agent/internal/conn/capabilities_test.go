package conn

import (
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func TestCapabilitiesFromPolicy(t *testing.T) {
	tests := []struct {
		name   string
		policy config.Policy
		want   *agentv1.Capabilities
	}{
		{
			name:   "all off",
			policy: config.Policy{},
			want:   &agentv1.Capabilities{},
		},
		{
			name:   "defaults",
			policy: config.Default().Policy,
			want: &agentv1.Capabilities{
				Terminal: true, Files: true, Firewall: true, Packages: true, Users: true,
				Services: true, Kubernetes: true, System: true,
				Containers: true, Gameservers: true, Backups: true, SelfUpdate: true,
				FileRoots: []string{"/etc", "/srv", "/var/log", "/home"},
			},
		},
		{
			name:   "services and system only",
			policy: config.Policy{Services: true, System: true, Files: config.FilesPolicy{AllowedRoots: []string{"/srv"}}},
			want:   &agentv1.Capabilities{Services: true, System: true},
		},
		{
			name:   "phase 3 capabilities",
			policy: config.Policy{Containers: true, Gameservers: true, Backups: true, ClusterTools: true},
			want:   &agentv1.Capabilities{Containers: true, Gameservers: true, Backups: true, Clustertools: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CapabilitiesFromPolicy(tt.policy); !proto.Equal(got, tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}
