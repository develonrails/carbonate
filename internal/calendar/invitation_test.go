package calendar

import (
	"errors"
	"strings"
	"testing"

	api "github.com/ProtonMail/go-proton-api"

	"github.com/develonrails/carbonate/internal/proton"
)

const theirMeeting = `BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//carbonate//test//EN
BEGIN:VEVENT
UID:meeting@example.com
DTSTAMP:20260915T080000Z
DTSTART;TZID=Europe/Amsterdam:20260930T110000
DTEND;TZID=Europe/Amsterdam:20260930T120000
RRULE:FREQ=WEEKLY;COUNT=4
EXDATE;TZID=Europe/Amsterdam:20261007T110000
SUMMARY:Planning, part one
ORGANIZER:mailto:boss@example.com
ATTENDEE;PARTSTAT=ACCEPTED:mailto:boss@example.com
ATTENDEE;PARTSTAT=NEEDS-ACTION;X-PM-TOKEN=abc:mailto:me@proton.me
END:VEVENT
END:VCALENDAR
`

func TestSameMeeting(t *testing.T) {
	for name, test := range map[string]struct {
		old, new string
		want     bool
	}{
		"unchanged":                  {"", "", true},
		"comma escaped":              {"Planning, part", `Planning\, part`, true},
		"written in UTC":             {"DTSTART;TZID=Europe/Amsterdam:20260930T110000", "DTSTART:20260930T090000Z", true},
		"rule in another order":      {"FREQ=WEEKLY;COUNT=4", "COUNT=4;FREQ=WEEKLY", true},
		"token dropped":              {";X-PM-TOKEN=abc", "", true},
		"address in capitals":        {"mailto:me@proton.me", "MAILTO:Me@Proton.me", true},
		"a reminder added":           {"END:VEVENT", "BEGIN:VALARM\nACTION:DISPLAY\nTRIGGER:-PT5M\nEND:VALARM\nEND:VEVENT", true},
		"moved":                      {"20260930T110000", "20260930T130000", false},
		"shorter":                    {"20260930T120000", "20260930T113000", false},
		"renamed":                    {"part one", "part two", false},
		"place added":                {"SUMMARY:", "LOCATION:Room 1\nSUMMARY:", false},
		"an occurrence skipped":      {"EXDATE;TZID=Europe/Amsterdam:20261007T110000", "EXDATE;TZID=Europe/Amsterdam:20261007T110000,20261014T110000", false},
		"accepted":                   {"PARTSTAT=NEEDS-ACTION", "PARTSTAT=ACCEPTED", false},
		"someone else invited along": {"END:VEVENT", "ATTENDEE:mailto:friend@example.com\nEND:VEVENT", false},
		"a guest left out":           {"ATTENDEE;PARTSTAT=ACCEPTED:mailto:boss@example.com\n", "", false},
		// The client last synced before the organiser answered.
		"another guest's answer out of date": {"PARTSTAT=ACCEPTED:mailto:boss", "PARTSTAT=NEEDS-ACTION:mailto:boss", true},
	} {
		sent := parse(t, strings.Replace(theirMeeting, test.old, test.new, 1))

		if got := sameMeeting(sent, parse(t, theirMeeting), []string{"me@proton.me"}); got != test.want {
			t.Errorf("%s: %v, want %v", name, got, test.want)
		}
	}
}

func TestOnlyInvitationsFromOthersAreProtected(t *testing.T) {
	withGuest := api.CalendarEvent{Attendees: []api.CalendarAttendee{{Token: "a"}}}

	own := &rawEvent{CalendarEvent: withGuest, IsOrganizer: 1}
	private := &rawEvent{IsOrganizer: 0}
	theirs := &rawEvent{CalendarEvent: withGuest, IsOrganizer: 0}

	if isInvitation(nil) || isInvitation(own) || isInvitation(private) {
		t.Error("an event of our own is taken for an invitation")
	}

	if !isInvitation(theirs) {
		t.Error("an invitation is not recognised")
	}

	boss := &proton.CalendarKeys{Addresses: []string{"me@proton.me", "boss@example.com"}}
	me := &proton.CalendarKeys{Addresses: []string{"me@proton.me"}}

	// An occurrence changed for the first time has nothing stored yet.
	if err := checkInvitation(parse(t, theirMeeting), nil, theirs, boss); !errors.Is(err, ErrNotOrganizer) {
		t.Errorf("a new exception to someone else's series: %v", err)
	}

	if err := checkInvitation(parse(t, theirMeeting), nil, nil, boss); err != nil {
		t.Errorf("a new meeting of our own: %v", err)
	}

	if err := checkInvitation(parse(t, theirMeeting), nil, nil, me); !errors.Is(err, ErrNotOrganizer) {
		t.Errorf("someone else's invitation, added by hand: %v", err)
	}
}
