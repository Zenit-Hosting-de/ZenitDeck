package server

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/api"
)

// issuesTicket reports whether a procedure hands out a WebSocket ticket:
// its name contains "Ticket" or its response message has a "ticket" field.
func issuesTicket(m protoreflect.MethodDescriptor) bool {
	if strings.Contains(string(m.Name()), "Ticket") {
		return true
	}
	return m.Output().Fields().ByName("ticket") != nil
}

// TestAPITokenDeniedCoversTickets guards SECURITY.md 4.5: API tokens can
// never obtain a WebSocket ticket. apiTokenDenied() is a hand-kept list, so
// a new ticket procedure must fail here until it is added, and a renamed or
// removed procedure must not linger in the list.
func TestAPITokenDeniedCoversTickets(t *testing.T) {
	denied := apiTokenDenied()
	var tickets []string
	for _, sd := range api.Services() {
		if sd == nil {
			t.Fatal("api.Services() contains a nil service descriptor")
		}
		ms := sd.Methods()
		for i := range ms.Len() {
			m := ms.Get(i)
			if !issuesTicket(m) {
				continue
			}
			proc := "/" + string(sd.FullName()) + "/" + string(m.Name())
			tickets = append(tickets, proc)
			if !denied[proc] {
				t.Errorf("%s issues a WebSocket ticket but is not in apiTokenDenied()", proc)
			}
		}
	}
	if len(tickets) < 4 {
		t.Fatalf("found only %d ticket procedures (%v): the detection is broken", len(tickets), tickets)
	}
}

func TestAPITokenDeniedEntriesExist(t *testing.T) {
	policy := api.Policy()
	for proc := range apiTokenDenied() {
		if _, ok := policy[proc]; !ok {
			t.Errorf("apiTokenDenied() lists %s, which is not in api.Policy() (renamed or removed?)", proc)
		}
	}
}
