package calendar

import (
	"errors"
	"strings"
	"testing"
)

func timed(lines ...string) string {
	return "BEGIN:VCALENDAR\nVERSION:2.0\nPRODID:-//carbonate//test//EN\nBEGIN:VEVENT\nUID:zones@carbonate.local\nDTSTAMP:20260914T180000Z\n" +
		strings.Join(lines, "\n") + "\nEND:VEVENT\nEND:VCALENDAR\n"
}

func TestLocalise(t *testing.T) {
	const copenhagen = ";TZID=Europe/Copenhagen:"

	for name, test := range map[string]struct {
		in, want []string
		asks     bool
	}{
		"a zone Proton knows": {
			in:   []string{"DTSTART" + copenhagen + "20260218T110000", "DTEND" + copenhagen + "20260218T115500"},
			want: []string{"DTSTART" + copenhagen + "20260218T110000", "DTEND" + copenhagen + "20260218T115500"},
		},
		"UTC by another name": {
			in:   []string{"DTSTART;TZID=Etc/UTC:20260218T110000", "DTEND;TZID=Etc/UTC:20260218T115500", "RRULE:FREQ=DAILY", "EXDATE;TZID=Etc/UTC:20260219T110000,20260220T110000"},
			want: []string{"DTSTART:20260218T110000Z", "DTEND:20260218T115500Z", "RRULE:FREQ=DAILY", "EXDATE:20260219T110000Z,20260220T110000Z"},
		},
		"no zone": {
			in:   []string{"DTSTART:20260218T110000", "DTEND:20260218T115500"},
			want: []string{"DTSTART" + copenhagen + "20260218T110000", "DTEND" + copenhagen + "20260218T115500"},
			asks: true,
		},
		"no zone, repeating until": {
			in:   []string{"DTSTART:20260218T110000", "DTEND:20260218T115500", "RRULE:FREQ=WEEKLY;UNTIL=20260318T110000"},
			want: []string{"DTSTART" + copenhagen + "20260218T110000", "RRULE:FREQ=WEEKLY;UNTIL=20260318T100000Z"},
			asks: true,
		},
		"UTC and whole days": {
			in:   []string{"DTSTART;VALUE=DATE:20260218", "DTEND;VALUE=DATE:20260219", "RRULE:FREQ=WEEKLY;UNTIL=20260318"},
			want: []string{"DTSTART;VALUE=DATE:20260218", "DTEND;VALUE=DATE:20260219", "RRULE:FREQ=WEEKLY;UNTIL=20260318"},
		},
		"an occurrence": {
			in:   []string{"DTSTART:20260218T120000Z", "RECURRENCE-ID;TZID=Etc/UTC:20260218T110000"},
			want: []string{"DTSTART:20260218T120000Z", "RECURRENCE-ID:20260218T110000Z"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			event, asked := parse(t, timed(test.in...)), false

			if err := localise(event, func() (string, error) { asked = true; return "Europe/Copenhagen", nil }); err != nil {
				t.Fatalf("localise: %v", err)
			}

			got := pick(event, sharedSigned, true)
			for _, line := range test.want {
				if !strings.Contains(got, line+"\r\n") {
					t.Errorf("want %s in:\n%s", line, got)
				}
			}

			if asked != test.asks {
				t.Errorf("asked for the time zone of the account: %v, want %v", asked, test.asks)
			}
		})
	}
}

func TestLocaliseNeedsTheZoneOfTheAccount(t *testing.T) {
	event := parse(t, timed("DTSTART:20260218T110000"))

	if err := localise(event, func() (string, error) { return "", errors.New("offline") }); err == nil {
		t.Error("an hour in no time zone was written without knowing which one to take")
	}
}
