package state

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// FuzzDecode feeds arbitrary Secret content to decode: it must never panic,
// and accepted material must be complete.
func FuzzDecode(f *testing.F) {
	f.Add([]byte(`{"agent_id":"a","cluster_id":"c","gateway_endpoint":"h:1","signing_keys":[]}`), []byte("-----BEGIN PRIVATE KEY-----\n-----END PRIVATE KEY-----\n"), []byte(""), []byte("x"))
	f.Add([]byte(`null`), []byte{}, []byte{}, []byte{})
	f.Add([]byte(`{}`), []byte("garbage"), []byte("-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"), []byte("ca"))
	f.Fuzz(func(t *testing.T, id, key, cert, ca []byte) {
		sec := &corev1.Secret{Data: map[string][]byte{KeyIdentity: id, KeyPrivate: key, KeyCert: cert, KeyCA: ca}}
		m, err := decode(sec)
		if err != nil {
			return
		}
		if m.Key == nil || len(m.CertPEM) == 0 || len(m.CAPEM) == 0 || m.Identity.Validate() != nil {
			t.Fatalf("incomplete material accepted: %+v", m)
		}
	})
}
