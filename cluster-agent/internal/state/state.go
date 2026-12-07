// Package state persists the cluster agent's identity in its own Secret
// (default zenitdeck-system/zenitdeck-cluster-agent) through the Kubernetes
// API. The agent only ever calls get and update on exactly that Secret name;
// RBAC grants nothing else (docs/cluster-agent.md).
//
// Keys of the Secret:
//
//	config.json   bootstrap configuration written by the panel (enroll_token is removed after registration)
//	agent.key     PKCS#8 PEM Ed25519 private key
//	agent.crt     PEM client certificate
//	ca.pem        PEM CA bundle
//	identity.json agent id, cluster id, gateway endpoint, trusted signing keys
package state

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"

	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/identity"
)

// Secret data keys.
const (
	KeyConfig   = "config.json"
	KeyPrivate  = "agent.key"
	KeyCert     = "agent.crt"
	KeyCA       = "ca.pem"
	KeyIdentity = "identity.json"
)

// ErrNotEnrolled is returned by Load when the Secret holds no identity.
var ErrNotEnrolled = errors.New("cluster agent is not registered")

// Store reads and writes the agent's own Secret.
type Store struct {
	client    kubernetes.Interface
	namespace string
	name      string
}

// NewStore returns a store for the Secret namespace/name.
func NewStore(client kubernetes.Interface, namespace, name string) *Store {
	return &Store{client: client, namespace: namespace, name: name}
}

// Load returns the persisted identity material, or ErrNotEnrolled when the
// Secret holds no identity yet. A partially written identity is an error.
func (s *Store) Load(ctx context.Context) (*identity.Material, error) {
	sec, err := s.get(ctx)
	if err != nil {
		return nil, err
	}
	return decode(sec)
}

// ConfigJSON returns the current config.json of the Secret (nil if absent).
func (s *Store) ConfigJSON(ctx context.Context) ([]byte, error) {
	sec, err := s.get(ctx)
	if err != nil {
		return nil, err
	}
	return sec.Data[KeyConfig], nil
}

func (s *Store) get(ctx context.Context) (*corev1.Secret, error) {
	sec, err := s.client.CoreV1().Secrets(s.namespace).Get(ctx, s.name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("read secret %s/%s: %w", s.namespace, s.name, err)
	}
	return sec, nil
}

func decode(sec *corev1.Secret) (*identity.Material, error) {
	idJSON, ok := sec.Data[KeyIdentity]
	if !ok || len(idJSON) == 0 {
		return nil, ErrNotEnrolled
	}
	var id identity.Identity
	if err := json.Unmarshal(idJSON, &id); err != nil {
		return nil, fmt.Errorf("parse %s: %w", KeyIdentity, err)
	}
	if err := id.Validate(); err != nil {
		return nil, err
	}
	key, err := identity.DecodeKey(sec.Data[KeyPrivate])
	if err != nil {
		return nil, err
	}
	if _, err := identity.ParseClientCertificate(sec.Data[KeyCert], key); err != nil {
		return nil, err
	}
	if len(sec.Data[KeyCA]) == 0 {
		return nil, errors.New("secret without CA bundle")
	}
	return &identity.Material{Key: key, CertPEM: sec.Data[KeyCert], CAPEM: sec.Data[KeyCA], Identity: id}, nil
}

// SaveEnrollment stores the complete material after registration and removes
// enroll_token from config.json in the same update (optimistic concurrency,
// retried on conflict).
func (s *Store) SaveEnrollment(ctx context.Context, m *identity.Material) error {
	keyPEM, err := identity.EncodeKey(m.Key)
	if err != nil {
		return err
	}
	if _, err := identity.ParseClientCertificate(m.CertPEM, m.Key); err != nil {
		return err
	}
	idJSON, err := encodeIdentity(m.Identity)
	if err != nil {
		return err
	}
	return s.update(ctx, func(sec *corev1.Secret) error {
		if cfg, ok := sec.Data[KeyConfig]; ok {
			stripped, err := config.WithoutEnrollToken(cfg)
			if err != nil {
				return err
			}
			sec.Data[KeyConfig] = stripped
		}
		sec.Data[KeyPrivate] = keyPEM
		sec.Data[KeyCert] = m.CertPEM
		sec.Data[KeyCA] = m.CAPEM
		sec.Data[KeyIdentity] = idJSON
		return nil
	})
}

// SaveCertificate stores a renewed certificate (and CA bundle if non-empty).
// The certificate must belong to the stored key.
func (s *Store) SaveCertificate(ctx context.Context, certPEM, caPEM []byte) error {
	return s.update(ctx, func(sec *corev1.Secret) error {
		key, err := identity.DecodeKey(sec.Data[KeyPrivate])
		if err != nil {
			return err
		}
		if _, err := identity.ParseClientCertificate(certPEM, key); err != nil {
			return err
		}
		sec.Data[KeyCert] = certPEM
		if len(caPEM) > 0 {
			sec.Data[KeyCA] = caPEM
		}
		return nil
	})
}

// SaveIdentity replaces identity.json (signing key updates).
func (s *Store) SaveIdentity(ctx context.Context, id identity.Identity) error {
	idJSON, err := encodeIdentity(id)
	if err != nil {
		return err
	}
	return s.update(ctx, func(sec *corev1.Secret) error {
		sec.Data[KeyIdentity] = idJSON
		return nil
	})
}

func encodeIdentity(id identity.Identity) ([]byte, error) {
	if err := id.Validate(); err != nil {
		return nil, err
	}
	data, err := json.MarshalIndent(id, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// update applies mutate to the latest version of the Secret and writes it with
// the read resourceVersion; conflicts are retried with a fresh read.
func (s *Store) update(ctx context.Context, mutate func(*corev1.Secret) error) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		sec, err := s.get(ctx)
		if err != nil {
			return err
		}
		sec = sec.DeepCopy()
		if sec.Data == nil {
			sec.Data = map[string][]byte{}
		}
		if err := mutate(sec); err != nil {
			return err
		}
		_, err = s.client.CoreV1().Secrets(s.namespace).Update(ctx, sec, metav1.UpdateOptions{})
		return err
	})
}
