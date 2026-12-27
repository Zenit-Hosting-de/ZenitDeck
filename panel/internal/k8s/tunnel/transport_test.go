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
	if got := req.Header["impersonate-user"]; len(got) != 1 || got[0] != "system:admin" {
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
