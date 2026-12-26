package calendar

import (
	"slices"
	"strings"
	"testing"
	"time"

	api "github.com/ProtonMail/go-proton-api"

	"github.com/develonrails/carbonate/internal/proton"
)

const ourMeeting = `BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//carbonate//test//EN
BEGIN:VEVENT
UID:meeting@example.com
DTSTAMP:20260914T180000Z
DTSTART;TZID=Europe/Copenhagen:20260916T110000
DTEND;TZID=Europe/Copenhagen:20260916T120000
SEQUENCE:3
SUMMARY:Standup
ORGANIZER:mailto:me@example.com
ATTENDEE;PARTSTAT=ACCEPTED:mailto:me@example.com
ATTENDEE;PARTSTAT=ACCEPTED:mailto:guest@proton.me
END:VEVENT
END:VCALENDAR
`

var (
	before = time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC)
	after  = time.Date(2026, 9, 17, 0, 0, 0, 0, time.UTC)
)

// kept is an event as Proton would give it back.
func kept(t *testing.T, ics string, keys *proton.CalendarKeys) *rawEvent {
	t.Helper()

	data := build(t, ics, keys, nil, nil)
	event := parse(t, ics)

	parts := func(cards []card) []api.CalendarEventPart {
		var out []api.CalendarEventPart
		for _, c := range cards {
			out = append(out, api.CalendarEventPart{Type: api.CalendarEventType(c.Type), Data: c.Data, Signature: c.Signature})
		}

		return out
	}

	out := &rawEvent{
		CalendarEvent: api.CalendarEvent{
			UID:             event.Props.Get("UID").Value,
			SharedKeyPacket: data.SharedKeyPacket,
			SharedEvents:    parts(data.SharedEventContent),
			AttendeesEvents: parts(data.AttendeesEventContent),
		},
		IsOrganizer:  1,
		RecurrenceID: recurrenceIDOf(event),
	}

	for _, a := range data.Attendees {
		out.Attendees = append(out.Attendees, api.CalendarAttendee{Token: a.Token, Status: api.CalendarAttendeeStatus(a.Status)})
	}

	return out
}

func TestGuestsHearOfWhatTheyCanSee(t *testing.T) {
	const reminder = "BEGIN:VALARM\nACTION:DISPLAY\nTRIGGER:-PT5M\nEND:VALARM\nEND:VEVENT"

	ck := calendarKeys(t)

	for name, test := range map[string]struct {
		old, new string
		now      time.Time
		told     bool
		answer   string
	}{
		"nothing changed":         {"", "", before, false, "ACCEPTED"},
		"a reminder":              {"END:VEVENT", reminder, before, false, "ACCEPTED"},
		"a guest more":            {"END:VEVENT", "ATTENDEE:mailto:new@example.com\nEND:VEVENT", before, false, "ACCEPTED"},
		"another title":           {"SUMMARY:Standup", "SUMMARY:Planning", before, true, "ACCEPTED"},
		"another time":            {"20260916T110000", "20260916T100000", before, true, "NEEDS-ACTION"},
		"it repeats":              {"SUMMARY:", "RRULE:FREQ=DAILY;COUNT=2\nSUMMARY:", before, true, "NEEDS-ACTION"},
		"an answer out of date":   {"PARTSTAT=ACCEPTED:mailto:guest", "PARTSTAT=NEEDS-ACTION:mailto:guest", before, false, "ACCEPTED"},
		"another title, too late": {"SUMMARY:Standup", "SUMMARY:Planning", after, false, "ACCEPTED"},
		"put off once it was over": {
			"DTSTART;TZID=Europe/Copenhagen:20260916T110000\nDTEND;TZID=Europe/Copenhagen:20260916T120000",
			"DTSTART;TZID=Europe/Copenhagen:20260918T110000\nDTEND;TZID=Europe/Copenhagen:20260918T120000",
			after, true, "NEEDS-ACTION",
		},
	} {
		event := parse(t, strings.Replace(ourMeeting, test.old, test.new, 1))
		got := updatedGuests(event, kept(t, ourMeeting, ck), ck, test.now)

		var want []string
		if test.told {
			want = []string{guestAddress}
		}

		if !slices.Equal(got, want) {
			t.Errorf("%s: told %v, want %v", name, got, want)
		}

		if answer := event.Props["ATTENDEE"][1].Params.Get("PARTSTAT"); answer != test.answer {
			t.Errorf("%s: the guest's answer became %s, want %s", name, answer, test.answer)
		}

		if own := event.Props["ATTENDEE"][0].Params.Get("PARTSTAT"); own != "ACCEPTED" {
			t.Errorf("%s: our own answer became %s", name, own)
		}
	}
}

// Guests who are not told of a new time have not been asked again either.
func TestAnswersStandWhenNobodyIsMailed(t *testing.T) {
	t.Setenv(noInvitations, "1")

	ck := calendarKeys(t)
	event := parse(t, strings.Replace(ourMeeting, "20260916T110000", "20260916T100000", 1))

	updatedGuests(event, kept(t, ourMeeting, ck), ck, before)

	if answer := event.Props["ATTENDEE"][1].Params.Get("PARTSTAT"); answer != "ACCEPTED" {
		t.Errorf("the guest's answer became %s", answer)
	}
}

// Proton asks its servers which addresses are the same person, so its token
// may not be the one carbonate would come up with.
func TestGuestKeepsTheTokenProtonGave(t *testing.T) {
	ck := calendarKeys(t)
	existing := kept(t, strings.Replace(ourMeeting, "PARTSTAT=ACCEPTED:mailto:guest", "X-PM-TOKEN=given;PARTSTAT=ACCEPTED:mailto:guest", 1), ck)

	event := parse(t, ourMeeting)
	updatedGuests(event, existing, ck, before)

	if token := event.Props["ATTENDEE"][1].Params.Get("X-PM-TOKEN"); token != "given" {
		t.Errorf("the guest's token became %q", token)
	}

	if got := newGuests(event, existing, ck.Email); len(got) != 0 {
		t.Errorf("%v would be invited again", got)
	}
}

func TestDeletedMeetingIsCalledOff(t *testing.T) {
	series := strings.Replace(ourMeeting, "SUMMARY:", "RRULE:FREQ=WEEKLY\nEXDATE;TZID=Europe/Copenhagen:20260923T110000\nSUMMARY:", 1)
	exception := strings.NewReplacer(
		"SUMMARY:", "RECURRENCE-ID:20260930T090000Z\nSUMMARY:",
		"20260916T1", "20260930T1",
		"END:VEVENT", "ATTENDEE:mailto:once@example.com\nEND:VEVENT",
	).Replace(ourMeeting)

	ck := calendarKeys(t)
	ck.Addresses = []string{ck.Email}

	off := cancellations([]rawEvent{*kept(t, exception, ck), *kept(t, series, ck)}, ck, before)
	if len(off) != 2 {
		t.Fatalf("%d cancellations, want one for the series and one for the occurrence", len(off))
	}

	if got := off[0].guests; !slices.Equal(got, []string{guestAddress}) {
		t.Errorf("told %v that the series is off", got)
	}

	if got := off[1].guests; !slices.Equal(got, []string{"once@example.com"}) {
		t.Errorf("told %v that the occurrence is off", got)
	}

	body, err := itip(off[0].event, methodCancel, ck.Email)
	if err != nil {
		t.Fatalf("itip: %v", err)
	}

	for _, want := range []string{"METHOD:CANCEL", "UID:meeting@example.com", "DTSTART:20260916T090000Z", "SEQUENCE:4", "STATUS:CANCELLED"} {
		if !strings.Contains(body, want) {
			t.Errorf("the cancellation lacks %s:\n%s", want, body)
		}
	}

	if strings.Contains(body, "TZID") || strings.Contains(body, "RRULE") {
		t.Errorf("the cancellation names a time zone it does not define:\n%s", body)
	}

	if got := off[1].event.Props.Get("RECURRENCE-ID").Value; got != "20260930T090000Z" {
		t.Errorf("the occurrence is named as %s", got)
	}
}

func TestNobodyIsToldOfThese(t *testing.T) {
	ck := calendarKeys(t)
	ck.Addresses = []string{ck.Email}

	theirs := kept(t, ourMeeting, ck)
	theirs.IsOrganizer = 0

	alone := kept(t, strings.Replace(ourMeeting, "ATTENDEE;PARTSTAT=ACCEPTED:mailto:guest@proton.me\n", "", 1), ck)

	for name, test := range map[string]struct {
		event *rawEvent
		now   time.Time
	}{
		"someone else's meeting":   {theirs, before},
		"a meeting that is over":   {kept(t, ourMeeting, ck), after},
		"a meeting without guests": {alone, before},
	} {
		if off := cancellations([]rawEvent{*test.event}, ck, test.now); len(off) != 0 {
			t.Errorf("%s: told %v", name, off[0].guests)
		}
	}
}

func TestIsOver(t *testing.T) {
	for rule, want := range map[string]bool{
		"":                           true,
		"RRULE:FREQ=DAILY;COUNT=1\n": true,
		"RRULE:FREQ=DAILY;COUNT=2\n": false,
		"RRULE:FREQ=DAILY;UNTIL=20260916T220000Z\n": true,
		"RRULE:FREQ=DAILY\n":                        false,
		"RRULE:FREQ=DAILY;COUNT=2\nEXDATE;TZID=Europe/Copenhagen:20260917T110000\n": true,
	} {
		if got := isOver(parse(t, strings.Replace(ourMeeting, "SUMMARY:", rule+"SUMMARY:", 1)), after); got != want {
			t.Errorf("%q: %v, want %v", rule, got, want)
		}
	}
}
