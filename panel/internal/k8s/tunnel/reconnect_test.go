package tunnel_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel/tunneltest"
)

// watch is an open streaming request through a tunnel.
type watch struct {
	body io.ReadCloser
	dec  *json.Decoder
}

func openWatch(t *testing.T, env *tunneltest.Env) *watch {
	t.Helper()
	tr := &tunnel.Transport{Dialer: env.Gateway, ClusterID: env.ClusterID, Identity: tunnel.BackgroundIdentity()}
	req, _ := http.NewRequest(http.MethodGet, "http://x/api/v1/watch", nil)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return &watch{body: resp.Body, dec: json.NewDecoder(resp.Body)}
}

// read reads n events (the fake API server sends one every 20 ms).
func (w *watch) read(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		var ev struct{ N int }
		if err := w.dec.Decode(&ev); err != nil {
			t.Fatalf("event %d: %v", i, err)
		}
	}
}

// ended reports when reading fails, at most after d.
func (w *watch) ended(d time.Duration) (time.Duration, bool) {
	start := time.Now()
	errc := make(chan error, 1)
	go func() {
		for {
			var ev struct{ N int }
			if err := w.dec.Decode(&ev); err != nil {
				errc <- err
				return
			}
		}
	}()
	select {
	case <-errc:
		return time.Since(start), true
	case <-time.After(d):
		_ = w.body.Close()
		return d, false
	}
}

func listNamespaces(env *tunneltest.Env) error {
	cs, err := newClient(env.Factory.BackgroundConfig(env.ClusterID))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = cs.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	return err
}

// TestTunnelSurvivesControlReconnect keeps a watch open while the agent's
// control stream reconnects (plain and with a renewed certificate).
func TestTunnelSurvivesControlReconnect(t *testing.T) {
	for _, renew := range []bool{false, true} {
		name := "reconnect"
		if renew {
			name = "renewal"
		}
		t.Run(name, func(t *testing.T) {
			env, _ := startEnv(t, tunneltest.Options{})
			oldSerial := env.Serial()
			w := openWatch(t, env)
			w.read(t, 3)

			env.RestartControl(t, tunneltest.RestartOptions{Renew: renew})
			w.read(t, 10) // the tunnel opened before the reconnect still carries data
			a, ok := env.Gateway.Agent(env.ClusterID)
			if !ok || a.Serial != env.Serial() || (renew && a.Serial == oldSerial) {
				t.Fatalf("agent after reconnect: %+v %v", a, ok)
			}
			if err := listNamespaces(env); err != nil {
				t.Fatalf("new tunnel after reconnect: %v", err)
			}
			waitOpenTunnels(t, env, 1)

			// A second reconnect: the tunnel still lives.
			env.RestartControl(t, tunneltest.RestartOptions{Renew: renew})
			w.read(t, 5)
			_ = w.body.Close()
			waitOpenTunnels(t, env, 0)
		})
	}
}

// TestTunnelCut checks that tunnels which outlived a reconnect still end at
// once when the panel disconnects the cluster (revocation, deletion), and
// after the reconnect grace when the agent does not come back.
func TestTunnelCut(t *testing.T) {
	t.Run("revocation after reconnect", func(t *testing.T) {
		env, _ := startEnv(t, tunneltest.Options{})
		w := openWatch(t, env)
		w.read(t, 2)
		env.RestartControl(t, tunneltest.RestartOptions{Renew: true})
		w.read(t, 2)
		env.RevokeCert(env.Serial())
		env.Gateway.Disconnect(env.ClusterID)
		if d, ok := w.ended(2 * time.Second); !ok {
			t.Fatalf("tunnel still open %s after the revocation", d)
		}
		waitOpenTunnels(t, env, 0)
		if env.Gateway.IsConnected(env.ClusterID) {
			t.Fatal("agent still connected")
		}
	})
	t.Run("disconnect while control is down", func(t *testing.T) {
		env, _ := startEnv(t, tunneltest.Options{Gateway: tunnel.Options{ReconnectGrace: time.Minute}})
		w := openWatch(t, env)
		w.read(t, 2)
		env.StopControl()
		w.read(t, 3) // within the grace the tunnel lives on
		env.Gateway.Disconnect(env.ClusterID)
		if d, ok := w.ended(2 * time.Second); !ok {
			t.Fatalf("tunnel still open %s after Disconnect", d)
		}
		waitOpenTunnels(t, env, 0)
	})
	t.Run("reconnect grace over", func(t *testing.T) {
		grace := 400 * time.Millisecond
		env, _ := startEnv(t, tunneltest.Options{Gateway: tunnel.Options{ReconnectGrace: grace}})
		w := openWatch(t, env)
		w.read(t, 2)
		env.StopControl()
		start := time.Now()
		w.read(t, 3)
		if _, ok := w.ended(5 * time.Second); !ok {
			t.Fatal("tunnel not cut after the reconnect grace")
		}
		if el := time.Since(start); el < grace-50*time.Millisecond {
			t.Fatalf("tunnel cut after %s, before the grace of %s", el, grace)
		}
		waitOpenTunnels(t, env, 0)
		if _, err := env.Gateway.Dial(context.Background(), env.ClusterID, tunnel.BackgroundIdentity()); !errors.Is(err, tunnel.ErrNotConnected) {
			t.Fatalf("dial without control stream: %v", err)
		}
	})
	t.Run("shutdown", func(t *testing.T) {
		env, _ := startEnv(t, tunneltest.Options{Gateway: tunnel.Options{ReconnectGrace: time.Minute}})
		w := openWatch(t, env)
		w.read(t, 2)
		env.StopControl()
		w.read(t, 1)
		env.Gateway.Shutdown()
		if _, ok := w.ended(2 * time.Second); !ok {
			t.Fatal("tunnel not cut by Shutdown")
		}
		waitOpenTunnels(t, env, 0)
	})
}

// TestTunnelPreviousCertificate opens tunnels through the agent's previous
// connection after a renewal reconnect: accepted while the previous
// certificate is valid, refused once it is revoked.
func TestTunnelPreviousCertificate(t *testing.T) {
	env, _ := startEnv(t, tunneltest.Options{Gateway: tunnel.Options{OpenTimeout: time.Second}})
	oldSerial := env.Serial()
	env.RestartControl(t, tunneltest.RestartOptions{Renew: true, TunnelsOnOldLink: true})
	if env.Serial() == oldSerial {
		t.Fatal("certificate not renewed")
	}
	if err := listNamespaces(env); err != nil {
		t.Fatalf("tunnel with the previous certificate: %v", err)
	}
	env.RevokeCert(oldSerial)
	conn, err := env.Gateway.Dial(context.Background(), env.ClusterID, tunnel.BackgroundIdentity())
	if err == nil {
		_ = conn.Close()
		t.Fatal("tunnel with a revoked previous certificate accepted")
	}
	if !errors.Is(err, tunnel.ErrOpenTimeout) {
		t.Fatalf("err = %v, want open timeout", err)
	}
	waitOpenTunnels(t, env, 0)
}
