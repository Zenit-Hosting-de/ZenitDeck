// Package protosafe makes messages built from local data safe to marshal.
//
// proto3 string fields must hold valid UTF-8: proto.Marshal (and therefore
// a gRPC Send) fails for the whole message otherwise. The agent copies a lot
// of text it does not control into messages (command output, mount points,
// GECOS fields, file names, journal fields), so a single stray byte — e.g.
// the CP437 label of an automounted USB stick — would make a result or a
// metrics batch unsendable and, on the control stream, tear down the
// connection. FixUTF8 is applied at the transport boundary as a last line of
// defense; parsers should still sanitize their own output.
package protosafe

import (
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// maxDepth bounds the recursion (messages built by the agent are shallow;
// this only guards against pathological self-referencing structures).
const maxDepth = 100

// FixUTF8 replaces invalid UTF-8 in every string field, repeated string,
// and map key or value of m (recursively) with U+FFFD. It reports whether
// anything was changed. m may be nil.
func FixUTF8(m proto.Message) bool {
	if m == nil {
		return false
	}
	return fixMessage(m.ProtoReflect(), 0)
}

func fix(s string) string { return strings.ToValidUTF8(s, "�") }

func fixMessage(m protoreflect.Message, depth int) bool {
	if depth > maxDepth || !m.IsValid() {
		return false
	}
	// Range must not mutate the message: collect the fields first.
	type field struct {
		fd protoreflect.FieldDescriptor
		v  protoreflect.Value
	}
	var fields []field
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		fields = append(fields, field{fd, v})
		return true
	})
	changed := false
	for _, f := range fields {
		fd, v := f.fd, f.v
		switch {
		case fd.IsMap():
			changed = fixMap(fd, v.Map(), depth) || changed
		case fd.IsList():
			l := v.List()
			for i := 0; i < l.Len(); i++ {
				switch fd.Kind() {
				case protoreflect.StringKind:
					if s := l.Get(i).String(); !utf8.ValidString(s) {
						l.Set(i, protoreflect.ValueOfString(fix(s)))
						changed = true
					}
				case protoreflect.MessageKind, protoreflect.GroupKind:
					changed = fixMessage(l.Get(i).Message(), depth+1) || changed
				}
			}
		case fd.Kind() == protoreflect.StringKind:
			if s := v.String(); !utf8.ValidString(s) {
				m.Set(fd, protoreflect.ValueOfString(fix(s)))
				changed = true
			}
		case fd.Kind() == protoreflect.MessageKind || fd.Kind() == protoreflect.GroupKind:
			changed = fixMessage(v.Message(), depth+1) || changed
		}
	}
	return changed
}

func fixMap(fd protoreflect.FieldDescriptor, mp protoreflect.Map, depth int) bool {
	keyStr := fd.MapKey().Kind() == protoreflect.StringKind
	valKind := fd.MapValue().Kind()
	type entry struct {
		k protoreflect.MapKey
		v protoreflect.Value
	}
	var entries []entry
	mp.Range(func(k protoreflect.MapKey, v protoreflect.Value) bool {
		entries = append(entries, entry{k, v})
		return true
	})
	changed := false
	for _, e := range entries {
		k, v := e.k, e.v
		switch valKind {
		case protoreflect.StringKind:
			if s := v.String(); !utf8.ValidString(s) {
				v = protoreflect.ValueOfString(fix(s))
				mp.Set(k, v)
				changed = true
			}
		case protoreflect.MessageKind, protoreflect.GroupKind:
			changed = fixMessage(v.Message(), depth+1) || changed
		}
		if keyStr {
			if s := k.String(); !utf8.ValidString(s) {
				mp.Clear(k)
				mp.Set(protoreflect.ValueOfString(fix(s)).MapKey(), v)
				changed = true
			}
		}
	}
	return changed
}
