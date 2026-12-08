package protosafe

import (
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
