package k8smetrics

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
)

type fakeGetter struct {
	body []byte
	err  error
}

func (f fakeGetter) GetRaw(context.Context, uuid.UUID, string) ([]byte, error) { return f.body, f.err }

func TestParseNodes(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		want    map[string]Usage
		wantErr bool
	}{
		{"empty", `{"items":[]}`, map[string]Usage{}, false},
		{"two nodes", `{"items":[
			{"metadata":{"name":"a"},"usage":{"cpu":"250m","memory":"1Gi"}},
			{"metadata":{"name":"b"},"usage":{"cpu":"1500000n","memory":"1024Ki"}}]}`,
			map[string]Usage{"a": {CPUCores: 0.25, MemoryBytes: 1 << 30}, "b": {CPUCores: 0.002, MemoryBytes: 1 << 20}}, false},
		{"invalid quantity skipped", `{"items":[{"metadata":{"name":"a"},"usage":{"cpu":"x","memory":"1Gi"}}]}`, map[string]Usage{}, false},
		{"no name skipped", `{"items":[{"metadata":{},"usage":{"cpu":"1","memory":"1"}}]}`, map[string]Usage{}, false},
		{"bad json", `{`, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseNodes([]byte(tt.body))
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
			if tt.wantErr {
				return
			}
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for k, w := range tt.want {
				g := got[k]
				if g.CPUCores != w.CPUCores || g.MemoryBytes != w.MemoryBytes {
					t.Errorf("%s: got %+v, want %+v", k, g, w)
				}
			}
		})
	}
}

func TestParsePods(t *testing.T) {
	body := `{"items":[{"metadata":{"name":"p","namespace":"ns"},"containers":[
		{"name":"a","usage":{"cpu":"100m","memory":"10Mi"}},
		{"name":"b","usage":{"cpu":"50m","memory":"5Mi"}}]},
		{"metadata":{"name":"q"},"containers":[]}]}`
	got, err := ParsePods([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	u, ok := got[PodKey{"ns", "p"}]
	if !ok || len(got) != 1 {
		t.Fatalf("got %v", got)
	}
	if u.CPUCores < 0.1499 || u.CPUCores > 0.1501 || u.MemoryBytes != 15<<20 {
		t.Errorf("usage = %+v", u)
	}
}

func TestUnavailable(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want error
	}{
		{"404", &StatusError{Code: 404}, ErrUnavailable},
		{"503", &StatusError{Code: 503}, ErrUnavailable},
		{"403 stays", &StatusError{Code: 403}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Nodes(context.Background(), fakeGetter{err: tt.err}, uuid.New())
			if tt.want != nil && !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
			if tt.want == nil && errors.Is(err, ErrUnavailable) {
				t.Fatalf("err = %v must not be ErrUnavailable", err)
			}
		})
	}
}
