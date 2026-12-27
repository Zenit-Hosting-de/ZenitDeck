package k8sresourcesapi

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"slices"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/informers"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// GetPodLogs implements K8sResourceServiceHandler (impersonated; Kubernetes
// RBAC on pods/log decides).
func (s *Service) GetPodLogs(ctx context.Context, req *connect.Request[apiv1.GetK8SPodLogsRequest], stream *connect.ServerStream[apiv1.K8SPodLogChunk]) error {
	m := req.Msg
	p := principal(ctx)
	if err := informers.ValidateNamespace(m.GetNamespace(), false); err != nil {
		return s.connectErr(err)
	}
	if err := informers.ValidateName(m.GetPod()); err != nil {
		return s.connectErr(err)
	}
	if c := m.GetContainer(); c != "" {
		if err := informers.ValidateLabel(c); err != nil {
			return invalid(err)
		}
	}
	tail := int64(m.GetTailLines())
	switch {
	case tail == 0:
		tail = int64(s.cfg.DefaultTailLines)
	case tail > int64(s.cfg.MaxTailLines):
		tail = int64(s.cfg.MaxTailLines)
	}
	if m.GetSinceSeconds() > 366*24*3600 {
		return invalidf("since_seconds too large")
	}
	id, info, err := s.cluster(ctx, m.GetClusterId())
	if err != nil {
		return s.connectErr(err)
	}
	cs, err := s.d.Clients.UserKube(id, kubeUser(p))
	if err != nil {
		return s.connectErr(err)
	}
	limit := s.cfg.MaxLogBytes
	opts := &corev1.PodLogOptions{
		Container: m.GetContainer(), Follow: m.GetFollow(), TailLines: &tail, Timestamps: m.GetTimestamps(),
		Previous: m.GetPrevious(), LimitBytes: &limit,
	}
	if ss := int64(m.GetSinceSeconds()); ss > 0 {
		opts.SinceSeconds = &ss
	}
	rctx, cancelRecheck := context.WithCancelCause(ctx)
	rc, err := cs.CoreV1().Pods(m.GetNamespace()).GetLogs(m.GetPod(), opts).Stream(rctx)
	if err != nil {
		cancelRecheck(nil)
		return s.connectErr(err)
	}
	var recheckDone chan struct{}
	if m.GetFollow() {
		areq := informers.AccessRequest{
			ClusterID: id, User: kubeUser(p), GVR: podsGVR, Subresource: "log",
			Namespace: m.GetNamespace(), Name: m.GetPod(),
		}
		interval := s.cfg.WatchAccessRecheck.Duration
		if interval <= 0 {
			interval = time.Minute
		}
		recheckDone = make(chan struct{})
		go func() {
			defer close(recheckDone)
			t := time.NewTicker(interval)
			defer t.Stop()
			for {
				select {
				case <-rctx.Done():
					return
				case <-t.C:
				}
				if err := s.recheckPrincipal(rctx, p); err != nil {
					if rctx.Err() == nil {
						cancelRecheck(err)
						_ = rc.Close()
					}
					return
				}
				var rerr error
				if info.ReadOnly {
					rerr = probePodLogs(rctx, cs, m.GetNamespace(), m.GetPod(), m.GetContainer())
				} else {
					rerr = s.d.Access.CheckAll(rctx, areq, "get")
				}
				if rerr != nil {
					if rctx.Err() == nil {
						cancelRecheck(rerr)
						_ = rc.Close()
					}
					return
				}
			}
		}()
	}
	err = s.copyLogs(rctx, rc, stream.Send)
	cancelRecheck(nil)
	_ = rc.Close()
	if recheckDone != nil {
		<-recheckDone
	}
	if cause := context.Cause(rctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return s.connectErr(cause)
	}
	return err
}

func probePodLogs(ctx context.Context, cs kubernetes.Interface, ns, pod, container string) error {
	one := int64(1)
	opts := &corev1.PodLogOptions{Container: container, TailLines: &one, LimitBytes: &one}
	prc, err := cs.CoreV1().Pods(ns).GetLogs(pod, opts).Stream(ctx)
	if err != nil {
		return err
	}
	_ = prc.Close()
	return nil
}

// copyLogs sends the log in chunks of valid UTF-8 (a rune split between
// reads is carried over) and stops at MaxLogBytes.
func (s *Service) copyLogs(ctx context.Context, r io.Reader, send func(*apiv1.K8SPodLogChunk) error) error {
	buf := make([]byte, s.cfg.LogChunkBytes)
	var carry []byte
	var total int64
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if ctx.Err() != nil {
				return s.connectErr(ctx.Err())
			}
			data := slices.Concat(carry, buf[:n])
			carry = nil
			// Keep an incomplete trailing rune for the next read.
			if cut := incompleteTail(data); cut > 0 {
				carry = append([]byte(nil), data[len(data)-cut:]...)
				data = data[:len(data)-cut]
			}
			total += int64(len(data))
			truncated := total >= s.cfg.MaxLogBytes
			if len(data) > 0 || truncated {
				if serr := send(&apiv1.K8SPodLogChunk{Data: toValidUTF8(data), Truncated: truncated}); serr != nil {
					return serr
				}
			}
			if truncated {
				return nil
			}
		}
		if errors.Is(err, io.EOF) {
			if len(carry) > 0 {
				return send(&apiv1.K8SPodLogChunk{Data: toValidUTF8(carry)})
			}
			return nil
		}
		if err != nil {
			if ctx.Err() != nil {
				return s.connectErr(ctx.Err())
			}
			return s.connectErr(err)
		}
	}
}

// incompleteTail returns the length of an incomplete UTF-8 sequence at the
// end of b (0 if none).
func incompleteTail(b []byte) int {
	for i := 1; i <= 3 && i <= len(b); i++ {
		c := b[len(b)-i]
		if c < 0x80 {
			return 0
		}
		if utf8.RuneStart(c) {
			if !utf8.FullRune(b[len(b)-i:]) {
				return i
			}
			return 0
		}
	}
	return 0
}

func toValidUTF8(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	return string([]rune(string(b)))
}

// --- secrets -----------------------------------------------------------------

// RevealSecret implements K8sResourceServiceHandler: one value in clear text,
// read on demand with the user's identity, audited before it is returned
// (no value without audit record).
func (s *Service) RevealSecret(ctx context.Context, req *connect.Request[apiv1.RevealK8SSecretRequest]) (*connect.Response[apiv1.RevealK8SSecretResponse], error) {
	m := req.Msg
	p := principal(ctx)
	clusterID, _ := parseCluster(m.GetClusterId())
	e := s.entry(ctx, ActionReveal, "get", target{cluster: clusterID, gvr: informers.SecretsGVR, namespace: m.GetNamespace(), name: m.GetName()}, false)
	e.Details["key"] = m.GetKey()
	if p.Role < minSecretReader {
		return nil, s.fail(ctx, e, connect.NewError(connect.CodePermissionDenied, errors.New("revealing secrets requires the operator role")))
	}
	if s.cfg.RevealFreshMFA && !p.FreshMFA(s.now(), s.d.FreshMFAWindow) {
		return nil, s.fail(ctx, e, auth.FreshMFAError())
	}
	if err := informers.ValidateSecretKey(m.GetKey()); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	id, _, err := s.cluster(ctx, m.GetClusterId())
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	rctx, cancel := s.timeout(ctx)
	defer cancel()
	o, err := informers.ReadSecret(rctx, s.d.Clients, id, kubeUser(p), m.GetNamespace(), m.GetName())
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	v, err := informers.SecretValue(o, m.GetKey())
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Result = audit.ResultOK
	if err := s.writeAudit(ctx, e); err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("audit failed"))
	}
	out := &apiv1.RevealK8SSecretResponse{ValueBase64: base64.StdEncoding.EncodeToString(v)}
	if utf8.Valid(v) {
		out.Value, out.IsUtf8 = string(v), true
	}
	return connect.NewResponse(out), nil
}
