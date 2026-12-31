package caldav

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ask sends a request to a calendar that does, or does not, offer to invite.
func ask(t *testing.T, invites bool, method, target, body string) (int, http.Header, string) {
	t.Helper()

	b := New(newFake(), nil)
	if invites {
		b.Schedule(func(context.Context) ([]string, error) {
			return []string{"me@proton.me", "alias@example.com"}, nil
		})
	}

	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Depth", "0")
	req.Header.Set("Content-Type", "application/xml")

	rec := httptest.NewRecorder()
	b.Handler().ServeHTTP(rec, req)

	return rec.Code, rec.Header(), rec.Body.String()
}

const whoAmI = `<propfind xmlns="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><prop><C:calendar-home-set/>` +
	`<C:calendar-user-address-set/><C:schedule-inbox-URL/><C:schedule-outbox-URL/></prop></propfind>`

// Apple's apps show the field for guests only when all of this is there.
func TestInvitationsAreOffered(t *testing.T) {
	for _, target := range []string{principalPath, homeSetPath, inboxPath, outboxPath} {
		if _, header, _ := ask(t, true, http.MethodOptions, target, ""); !strings.Contains(header.Get("DAV"), "calendar-access, calendar-auto-schedule") {
			t.Errorf("OPTIONS %s: DAV = %q", target, header.Get("DAV"))
		}
	}

	status, _, body := ask(t, true, "PROPFIND", principalPath, whoAmI)
	if status != http.StatusMultiStatus || strings.Contains(body, "404") {
		t.Fatalf("the principal leaves something unanswered (%d):\n%s", status, body)
	}

	for _, want := range []string{
		homeSetPath, inboxPath, outboxPath,
		`preferred="1">mailto:me@proton.me<`, `>mailto:alias@example.com<`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("no %q in\n%s", want, body)
		}
	}

	for target, kind := range map[string]string{inboxPath: "schedule-inbox", outboxPath: "schedule-outbox"} {
		if status, _, body := ask(t, true, "PROPFIND", target, ""); status != http.StatusMultiStatus || !strings.Contains(body, "<C:"+kind+"/>") {
			t.Errorf("PROPFIND %s: %d\n%s", target, status, body)
		}
	}
}

// When carbonate mails nobody, a client must not be told that it will.
func TestInvitationsAreNotOfferedWhenOff(t *testing.T) {
	if _, header, _ := ask(t, false, http.MethodOptions, principalPath, ""); strings.Contains(header.Get("DAV"), "schedule") {
		t.Errorf("DAV = %q", header.Get("DAV"))
	}

	if _, _, body := ask(t, false, "PROPFIND", principalPath, whoAmI); strings.Contains(body, inboxPath) {
		t.Errorf("the principal names an inbox:\n%s", body)
	}
}

// Adding a guest asks when they are free, and an error there stops the guest
// from being added.
func TestFreeBusyIsAnsweredForEveryGuest(t *testing.T) {
	const request = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nMETHOD:REQUEST\r\nBEGIN:VFREEBUSY\r\nUID:1\r\n" +
		"DTSTAMP:20260920T090000Z\r\nDTSTART:20260920T090000Z\r\nDTEND:20260921T090000Z\r\nORGANIZER:mailto:me@proton.me\r\n" +
		"ATTENDEE:mailto:a@example.com\r\nATTENDEE:mailto:b@example.com\r\nEND:VFREEBUSY\r\nEND:VCALENDAR\r\n"

	status, _, body := ask(t, true, http.MethodPost, outboxPath, request)
	if status != http.StatusOK {
		t.Fatalf("status %d:\n%s", status, body)
	}

	for _, guest := range []string{"mailto:a@example.com", "mailto:b@example.com"} {
		if !strings.Contains(body, `>`+guest+`</href></recipient><request-status>3.8;`) {
			t.Errorf("no answer for %s in\n%s", guest, body)
		}
	}
}
