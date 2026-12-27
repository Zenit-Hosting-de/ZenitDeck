package tunnel

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
)

type captureFrameStream struct {
	mu      sync.Mutex
	written bytes.Buffer
	wroteCh chan struct{}
	once    sync.Once
	recvCh  chan *clusteragentv1.TunnelFrame
}

func newCaptureFrameStream(response string) *captureFrameStream {
	ch := make(chan *clusteragentv1.TunnelFrame, 2)
	ch <- &clusteragentv1.TunnelFrame{
		StreamId: "stream-1",
		Frame:    &clusteragentv1.TunnelFrame_Data{Data: &clusteragentv1.TunnelData{Data: []byte(response)}},
	}
	close(ch)
	return &captureFrameStream{recvCh: ch, wroteCh: make(chan struct{})}
}

func (s *captureFrameStream) Send(frame *clusteragentv1.TunnelFrame) error {
	if data := frame.GetData().GetData(); len(data) > 0 {
		s.mu.Lock()
		s.written.Write(data)
		done := bytes.Contains(s.written.Bytes(), []byte("\r\n\r\n"))
		s.mu.Unlock()
		if done {
			s.once.Do(func() { close(s.wroteCh) })
		}
	}
	return nil
}

func (s *captureFrameStream) Recv() (*clusteragentv1.TunnelFrame, error) {
	<-s.wroteCh
	f, ok := <-s.recvCh
	if !ok {
		return nil, io.EOF
	}
	return f, nil
}

func (s *captureFrameStream) raw() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.written.String()
}

type captureDialer struct {
	stream *captureFrameStream
}

func (d captureDialer) Dial(_ context.Context, clusterID uuid.UUID, _ Identity) (*Conn, error) {
	return newConn(d.stream, "stream-1", clusterID.String(), func() {}), nil
}

func TestTransportStripsNonCanonicalSensitiveHeaders(t *testing.T) {
	stream := newCaptureFrameStream("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
	tr := &Transport{
		Dialer:    captureDialer{stream: stream},
		ClusterID: uuid.New(),
		Identity:  BackgroundIdentity(),
	}
	req, err := http.NewRequest(http.MethodGet, "http://example.invalid/api/v1/namespaces", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Bypass http.Header.Set to insert non-canonical keys directly into the map.
	req.Header["impersonate-user"] = []string{"system:admin"}
	req.Header["Impersonate-Extra-foo"] = []string{"bar"}
	req.Header["IMPERSONATE-GROUP"] = []string{"system:masters"}
	req.Header["x-remote-user"] = []string{"system:admin"}
	req.Header["X-Remote-Group"] = []string{"system:masters"}
	req.Header["X-Remote-Extra-baz"] = []string{"qux"}
	req.Header["authorization"] = []string{"Bearer secret-token"}
	req.Header["Authorization"] = []string{"Bearer canonical-secret"}
	req.Header["X-Keep-Me"] = []string{"yes"}

	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if string(body) != "ok" {
		t.Fatalf("body = %q, want ok", body)
	}

	wire := stream.raw()
	lower := strings.ToLower(wire)
	for _, forbidden := range []string{
		"impersonate-user",
		"impersonate-extra-foo",
		"impersonate-group",
		"x-remote-user",
		"x-remote-group",
		"x-remote-extra-baz",
		"authorization:",
		"system:admin",
		"system:masters",
		"secret-token",
		"canonical-secret",
	} {
		if strings.Contains(lower, forbidden) {
			t.Errorf("wire request leaked %q:\n%s", forbidden, wire)
		}
	}
	if !strings.Contains(wire, "X-Keep-Me: yes\r\n") {
		t.Errorf("wire request dropped benign header:\n%s", wire)
	}
	// Original request must not be mutated.
	var got []string
	for k, v := range req.Header {
		if k == "impersonate-user" {
			got = v
		}
	}
	if len(got) != 1 || got[0] != "system:admin" {
		t.Errorf("caller request header mutated: %v", got)
	}
}

func TestIsReadRequestNonCanonicalConnectionUpgrade(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "http://example.invalid/api/v1/namespaces", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header["connection"] = []string{"keep-alive, Upgrade"}
	if IsReadRequest(req) {
		t.Fatal("non-canonical connection: upgrade must not be treated as a read request")
	}
}

func TestIsReadRequestUpgradeHeader(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "http://example.invalid/api/v1/namespaces", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header["upgrade"] = []string{"websocket"}
	if IsReadRequest(req) {
		t.Fatal("non-canonical Upgrade header must not be treated as a read request")
	}
}

func TestTransportUpgradeValidation(t *testing.T) {
	cases := []struct {
		name     string
		reqHdr   http.Header
		response string
		wantErr  bool
		wantConn string
	}{
		{
			name:     "valid matching websocket upgrade",
			reqHdr:   http.Header{"Connection": {"Upgrade"}, "Upgrade": {"websocket"}},
			response: "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n",
			wantErr:  false,
		},
		{
			name:     "mismatched 101 upgrade rejected",
			reqHdr:   http.Header{"Connection": {"Upgrade"}, "Upgrade": {"websocket"}},
			response: "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\n",
			wantErr:  true,
		},
		{
			name:     "101 missing Connection upgrade rejected",
			reqHdr:   http.Header{"Connection": {"Upgrade"}, "Upgrade": {"websocket"}},
			response: "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n\r\n",
			wantErr:  true,
		},
		{
			name:     "multi-value request Upgrade rejected",
			reqHdr:   http.Header{"Connection": {"Upgrade"}, "Upgrade": {"websocket", "h2c"}},
			response: "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n",
			wantErr:  true,
		},
		{
			name:     "Connection upgrade without Upgrade closes request",
			reqHdr:   http.Header{"Connection": {"Upgrade"}},
			response: "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok",
			wantErr:  false,
			wantConn: "connection: close",
		},
		{
			name:     "multi-value 101 response Upgrade rejected",
			reqHdr:   http.Header{"Connection": {"Upgrade"}, "Upgrade": {"websocket"}},
			response: "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nUpgrade: h2c\r\n\r\n",
			wantErr:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stream := newCaptureFrameStream(tc.response)
			tr := &Transport{
				Dialer:    captureDialer{stream: stream},
				ClusterID: uuid.New(),
				Identity:  Identity{User: "alice"},
			}
			req, err := http.NewRequest(http.MethodGet, "http://example.invalid/api/v1/namespaces/default/pods/p/exec", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header = tc.reqHdr.Clone()
			resp, err := tr.RoundTrip(req)
			if tc.wantErr {
				if err == nil {
					_ = resp.Body.Close()
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("RoundTrip: %v", err)
			}
			_ = resp.Body.Close()
			if tc.wantConn != "" && !strings.Contains(strings.ToLower(stream.raw()), tc.wantConn) {
				t.Fatalf("expected %q on wire:\n%s", tc.wantConn, stream.raw())
			}
		})
	}
}
