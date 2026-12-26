package caldav

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"path"
	"strings"

	"github.com/emersion/go-ical"

	"github.com/develonrails/carbonate/internal/davcompat"
)

// A client offers to invite people only where the server says it will tell
// them (RFC 6638). carbonate does, on every write, so all that is missing is
// saying so. Apple's apps want all of it before they show the field: the class
// in the DAV header, who the account is, and an inbox and an outbox.
const (
	scheduleClass = "calendar-auto-schedule"
	inboxPath     = principalPath + "inbox/"
	outboxPath    = principalPath + "outbox/"
)

// Schedule makes clients offer invitations. addresses returns the addresses
// that are the account's own, the one invitations are sent from first.
//
// Without it nothing is announced, which is right when carbonate mails
// nobody: a client would leave the telling to a server that does not.
func (b *Backend) Schedule(addresses func(ctx context.Context) ([]string, error)) {
	b.addresses = addresses
}

// ownAddresses asks for the addresses once, and again only if that failed.
func (b *Backend) ownAddresses(ctx context.Context) ([]string, error) {
	b.scheduling.Lock()
	defer b.scheduling.Unlock()

	if b.known == nil {
		known, err := b.addresses(ctx)
		if err != nil {
			return nil, err
		}

		b.known = known
	}

	return b.known, nil
}

// scheduleProperties are what the principal says about invitations.
func (b *Backend) scheduleProperties(ctx context.Context, p string) []davcompat.Property {
	if path.Clean(p) != path.Clean(principalPath) {
		return nil
	}

	addresses, err := b.ownAddresses(ctx)
	if err != nil || len(addresses) == 0 {
		return nil
	}

	const caldavNS = ` xmlns="urn:ietf:params:xml:ns:caldav"`

	var own strings.Builder
	for i, address := range addresses {
		preferred := ""
		if i == 0 {
			preferred = ` preferred="1"`
		}

		fmt.Fprintf(&own, `<href xmlns="DAV:"%s>mailto:%s</href>`, preferred, html.EscapeString(address))
	}

	return []davcompat.Property{
		{Name: "calendar-user-address-set", XML: `<calendar-user-address-set` + caldavNS + `>` + own.String() + `</calendar-user-address-set>`},
		{Name: "calendar-user-type", XML: `<calendar-user-type` + caldavNS + `>INDIVIDUAL</calendar-user-type>`},
		{Name: "schedule-inbox-URL", XML: `<schedule-inbox-URL` + caldavNS + `><href xmlns="DAV:">` + inboxPath + `</href></schedule-inbox-URL>`},
		{Name: "schedule-outbox-URL", XML: `<schedule-outbox-URL` + caldavNS + `><href xmlns="DAV:">` + outboxPath + `</href></schedule-outbox-URL>`},
	}
}

// serveSchedule answers for the inbox and the outbox, reporting whether the
// request was for one of them. go-webdav would take either for a home set.
func (b *Backend) serveSchedule(w http.ResponseWriter, r *http.Request) bool {
	kind := ""

	switch path.Clean(r.URL.Path) + "/" {
	case inboxPath:
		kind = "schedule-inbox"
	case outboxPath:
		kind = "schedule-outbox"
	default:
		return false
	}

	switch {
	case r.Method == http.MethodOptions:
		w.Header().Set("DAV", "1, 3, calendar-access, "+scheduleClass)
		w.Header().Set("Allow", "OPTIONS, PROPFIND, REPORT, GET, HEAD, POST")
		w.WriteHeader(http.StatusNoContent)

	case r.Method == "PROPFIND":
		multistatus(w, `<response><href>`+html.EscapeString(r.URL.Path)+`</href><propstat><prop>`+
			`<resourcetype><collection/><C:`+kind+`/></resourcetype><displayname>`+kind+`</displayname>`+
			`<getctag xmlns="http://calendarserver.org/ns/">empty</getctag>`+
			`</prop><status>HTTP/1.1 200 OK</status></propstat></response>`)

	// The inbox is always empty: Proton puts invitations in the calendar.
	case r.Method == "REPORT":
		multistatus(w, "")

	case r.Method == http.MethodGet || r.Method == http.MethodHead:
		w.WriteHeader(http.StatusOK)

	case r.Method == http.MethodPost && kind == "schedule-outbox":
		serveFreeBusy(w, r)

	default:
		http.Error(w, r.Method+" is not supported here", http.StatusMethodNotAllowed)
	}

	return true
}

func multistatus(w http.ResponseWriter, responses string) {
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><multistatus xmlns="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav">`+responses+`</multistatus>`)
}

// serveFreeBusy answers a client asking when guests are free, which Apple's
// apps do as soon as one is added. carbonate does not know, and says so for
// each of them rather than claiming they are.
func serveFreeBusy(w http.ResponseWriter, r *http.Request) {
	cal, err := ical.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode()
	if err != nil {
		http.Error(w, "cannot read the request: "+err.Error(), http.StatusBadRequest)

		return
	}

	var out strings.Builder

	for _, child := range cal.Children {
		if child.Name != ical.CompFreeBusy {
			continue
		}

		for _, guest := range child.Props["ATTENDEE"] {
			fmt.Fprintf(&out, `<response><recipient><href xmlns="DAV:">%s</href></recipient><request-status>3.8;No authority</request-status></response>`, html.EscapeString(guest.Value))
		}
	}

	if out.Len() == 0 {
		http.Error(w, "only free-busy requests are answered here; invitations are sent when the event is saved", http.StatusForbidden)

		return
	}

	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><schedule-response xmlns="urn:ietf:params:xml:ns:caldav">`+out.String()+`</schedule-response>`)
}
