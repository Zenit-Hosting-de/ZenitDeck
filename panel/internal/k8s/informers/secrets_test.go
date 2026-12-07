package informers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func secret(data, stringData map[string]any, ann map[string]string) *unstructured.Unstructured {
	u := obj("v1", "Secret", "a", "s", nil)
	if data != nil {
		u.Object["data"] = data
	}
	if stringData != nil {
		u.Object["stringData"] = stringData
	}
	if ann != nil {
		u.SetAnnotations(ann)
	}
	return u
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func TestMaskSecret(t *testing.T) {
	tests := []struct {
		name     string
		in       *unstructured.Unstructured
		wantKeys []string
		secrets  []string // must not appear in the masked JSON
	}{
		{"data", secret(map[string]any{"password": b64("hunter2"), "user": b64("admin")}, nil, nil), []string{"password", "user"}, []string{b64("hunter2"), b64("admin")}},
		{"stringData", secret(nil, map[string]any{"token": "s3cr3t"}, nil), []string{"token"}, []string{"s3cr3t"}},
		{"both merged", secret(map[string]any{"a": b64("x1")}, map[string]any{"a": "x1", "b": "y2"}, nil), []string{"a", "b"}, []string{b64("x1"), "x1", "y2"}},
		{"last applied", secret(map[string]any{"k": b64("v")}, nil, map[string]string{lastApplied: `{"data":{"k":"` + b64("v") + `"}}`, "other": "keep"}),
			[]string{"k"}, []string{b64("v")}},
		{"empty", secret(nil, nil, nil), []string{}, nil},
		{"unexpected shape dropped", func() *unstructured.Unstructured { u := secret(nil, nil, nil); u.Object["data"] = "c2VjcmV0"; return u }(), []string{}, []string{"c2VjcmV0"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			keys := MaskSecret(tc.in)
			if strings.Join(keys, ",") != strings.Join(tc.wantKeys, ",") {
				t.Fatalf("keys = %v, want %v", keys, tc.wantKeys)
			}
			b, _ := json.Marshal(tc.in.Object)
			for _, s := range tc.secrets {
				if strings.Contains(string(b), s) {
					t.Fatalf("masked object still contains %q: %s", s, b)
				}
			}
			if ann := tc.in.GetAnnotations(); ann != nil && ann["other"] != "" && ann["other"] != "keep" {
				t.Fatal("other annotation changed")
			}
		})
	}
}

func TestMaskIfSecret(t *testing.T) {
	cm := obj("v1", "ConfigMap", "a", "c", nil)
	cm.Object["data"] = map[string]any{"k": "visible"}
	if MaskIfSecret(cm) || cm.Object["data"].(map[string]any)["k"] != "visible" {
		t.Fatal("ConfigMap masked")
	}
	s := secret(map[string]any{"k": b64("v")}, nil, nil)
	if !MaskIfSecret(s) || s.Object["data"].(map[string]any)["k"] != MaskedValue {
		t.Fatal("Secret not masked")
	}
	if MaskIfSecret(nil) {
		t.Fatal("nil masked")
	}
}

func TestSecretValue(t *testing.T) {
	s := secret(map[string]any{"pw": b64("hunter2"), "bad": "!!", "num": 5}, map[string]any{"sd": "plain"}, nil)
	tests := []struct {
		key     string
		want    string
		wantErr error
		anyErr  bool
	}{
		{"pw", "hunter2", nil, false},
		{"sd", "plain", nil, false},
		{"missing", "", ErrSecretKeyMissing, false},
		{"../x", "", ErrInvalidSecretKey, false},
		{"", "", ErrInvalidSecretKey, false},
		{"bad", "", nil, true},
		{"num", "", nil, true},
	}
	for _, tc := range tests {
		t.Run(tc.key, func(t *testing.T) {
			v, err := SecretValue(s, tc.key)
			switch {
			case tc.anyErr:
				if err == nil {
					t.Fatal("no error")
				}
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
			case err != nil || string(v) != tc.want:
				t.Fatalf("value = %q, %v", v, err)
			}
		})
	}
}

func TestReadSecretImpersonatedAndValidated(t *testing.T) {
	s := secret(map[string]any{"pw": b64("x")}, nil, nil)
	fc := &fakeClients{userDyn: newFakeDynamic(s)}
	u := User{Name: "carol", Roles: []string{"operator"}}
	got, err := ReadSecret(context.Background(), fc, uuid.New(), u, "a", "s")
	if err != nil || got.GetName() != "s" {
		t.Fatalf("ReadSecret = %v, %v", got, err)
	}
	if len(fc.users) != 1 || fc.users[0].Name != "carol" {
		t.Fatalf("not impersonated: %v", fc.users)
	}
	for _, bad := range [][2]string{{"", "s"}, {"A", "s"}, {"a", "../s"}, {"a", ""}} {
		if _, err := ReadSecret(context.Background(), fc, uuid.New(), u, bad[0], bad[1]); err == nil {
			t.Fatalf("ReadSecret(%q, %q) accepted", bad[0], bad[1])
		}
	}
}
