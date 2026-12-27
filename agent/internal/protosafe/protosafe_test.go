package protosafe

import (
	"bytes"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func TestFixUTF8(t *testing.T) {
	bad := "x\xff\xfey"
	m := &agentv1.AgentMessage{Msg: &agentv1.AgentMessage_Event{Event: &agentv1.Event{
		Kind:       bad,
		Message:    "ok",
		Attributes: map[string]string{bad: "v", "k": bad, "fine": "fine"},
	}}}
	if _, err := proto.Marshal(m); err == nil {
		t.Fatal("test message should not marshal")
	}
	if !FixUTF8(m) {
		t.Fatal("FixUTF8 reported no change")
	}
	if _, err := proto.Marshal(m); err != nil {
		t.Fatalf("still not marshalable: %v", err)
	}
	ev := m.GetEvent()
	if ev.GetKind() != "x�y" || ev.GetMessage() != "ok" || ev.GetAttributes()["k"] != "x�y" ||
		ev.GetAttributes()["x�y"] != "v" || ev.GetAttributes()["fine"] != "fine" || len(ev.GetAttributes()) != 3 {
		t.Fatalf("unexpected result %v", ev)
	}
	if FixUTF8(m) {
		t.Fatal("second FixUTF8 changed something")
	}
	if FixUTF8(nil) {
		t.Fatal("nil changed")
	}
}

func TestFixUTF8NestedLists(t *testing.T) {
	res := &agentv1.ActionResult{ActionId: "a", Error: "stderr: \xc3"}
	ul := &agentv1.UserList{Users: []*agentv1.LocalUser{{Name: "alice", Comment: "J\xfcrgen", Groups: []string{"ok", "b\xe4d"}}}}
	for _, m := range []proto.Message{res, ul} {
		FixUTF8(m)
		if _, err := proto.Marshal(m); err != nil {
			t.Fatalf("%T: %v", m, err)
		}
	}
	if ul.GetUsers()[0].GetGroups()[1] != "b�d" {
		t.Fatalf("groups = %q", ul.GetUsers()[0].GetGroups())
	}
}

// FuzzFixUTF8 checks that any string content becomes marshalable and that
// valid content is left alone.
func FuzzFixUTF8(f *testing.F) {
	f.Add("ok", "k", "v", "\xff")
	f.Add("\xc3", "\xed\xa0\x80", "a\x00b", "")
	f.Fuzz(func(t *testing.T, a, k, v, e string) {
		ul := &agentv1.UserList{Users: []*agentv1.LocalUser{{Name: a, Groups: []string{k, v}}}}
		ev := &agentv1.Event{Kind: a, Attributes: map[string]string{k: v}}
		res := &agentv1.ActionResult{Error: e}
		for _, m := range []proto.Message{ul, ev, res} {
			before := proto.Clone(m)
			_, errBefore := proto.Marshal(m)
			changed := FixUTF8(m)
			if _, err := proto.Marshal(m); err != nil {
				t.Fatalf("%T not marshalable after FixUTF8: %v", m, err)
			}
			if errBefore == nil && (changed || !proto.Equal(before, m)) {
				t.Fatalf("%T: valid message changed", m)
			}
		}
	})
}

func TestFixUTF8TypedNilAndBytes(t *testing.T) {
	var typedNil *agentv1.Event
	if FixUTF8(typedNil) {
		t.Fatal("typed nil reported change")
	}
	raw := []byte{0xff, 0xfe, 0x00, 0x01}
	sk := &agentv1.SigningKey{KeyId: "k\x00\xff", PublicKey: append([]byte(nil), raw...)}
	if !FixUTF8(sk) {
		t.Fatal("expected change on KeyId")
	}
	if sk.GetKeyId() != "k\x00\uFFFD" {
		t.Fatalf("KeyId = %q", sk.GetKeyId())
	}
	if !bytes.Equal(sk.GetPublicKey(), raw) {
		t.Fatalf("bytes field modified: %x", sk.GetPublicKey())
	}
	if _, err := proto.Marshal(sk); err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
}

func TestFixUTF8MapKeyCollisions(t *testing.T) {
	// Valid key matching fixed form must never be overwritten by an invalid key.
	for i := 0; i < 20; i++ {
		ev := &agentv1.Event{
			Attributes: map[string]string{
				"\uFFFD": "keep",
				"\xff":   "drop1",
				"\xfe":   "drop2",
			},
		}
		if !FixUTF8(ev) {
			t.Fatal("expected change")
		}
		if got := ev.GetAttributes(); len(got) != 1 || got["\uFFFD"] != "keep" {
			t.Fatalf("iter %d: attributes = %#v", i, got)
		}
		if _, err := proto.Marshal(ev); err != nil {
			t.Fatalf("marshal failed: %v", err)
		}
	}

	// Colliding invalid keys resolve deterministically (smallest original key wins).
	for i := 0; i < 20; i++ {
		ev := &agentv1.Event{
			Attributes: map[string]string{
				"a\xfe": "first",
				"a\xff": "second",
			},
		}
		if !FixUTF8(ev) {
			t.Fatal("expected change")
		}
		if got := ev.GetAttributes(); len(got) != 1 || got["a\uFFFD"] != "first" {
			t.Fatalf("iter %d: attributes = %#v", i, got)
		}
		if _, err := proto.Marshal(ev); err != nil {
			t.Fatalf("marshal failed: %v", err)
		}
	}
}

func TestFixUTF8SharedDAGAndConcurrent(t *testing.T) {
	shared := &agentv1.LocalUser{Name: "u\xff", Groups: []string{"g\xfe"}}
	ul := &agentv1.UserList{Users: []*agentv1.LocalUser{shared, shared, shared}}
	if !FixUTF8(ul) {
		t.Fatal("expected change")
	}
	if shared.GetName() != "u\uFFFD" || shared.GetGroups()[0] != "g\uFFFD" {
		t.Fatalf("shared user = %+v", shared)
	}
	if FixUTF8(ul) {
		t.Fatal("second FixUTF8 changed shared message")
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				m := &agentv1.Event{Kind: "k\xff", Attributes: map[string]string{"\xfe": "v\xc3"}}
				if !FixUTF8(m) {
					t.Error("expected change")
				}
				if _, err := proto.Marshal(m); err != nil {
					t.Errorf("marshal: %v", err)
				}
			}
		}()
	}
	wg.Wait()
}
