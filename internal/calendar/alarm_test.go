package calendar

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

const withAlarm = `BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//carbonate//test//EN
BEGIN:VEVENT
UID:alarm@carbonate.local
DTSTAMP:20260915T080000Z
DTSTART:20260930T090000Z
SUMMARY:Standup
BEGIN:VALARM
ACTION:DISPLAY
TRIGGER:-PT15M
DESCRIPTION:Reminder
END:VALARM
END:VEVENT
END:VCALENDAR
`

// A reminder used to be accepted and thrown away without a word, because
// VALARM is a child component and the split works on properties.
func TestAlarmsAreCollected(t *testing.T) {
	got := alarmsOf(parse(t, withAlarm))

	if len(got) != 1 {
		t.Fatalf("collected %d alarms, want 1", len(got))
	}

	if got[0].Trigger != "-PT15M" {
		t.Errorf("trigger = %q, want %q", got[0].Trigger, "-PT15M")
	}

	if got[0].Type != notifyDevice {
		t.Errorf("type = %d, want a device notification", got[0].Type)
	}
}

func TestEmailAlarmKeepsItsKind(t *testing.T) {
	ics := strings.Replace(withAlarm, "ACTION:DISPLAY", "ACTION:EMAIL", 1)

	got := alarmsOf(parse(t, ics))

	if len(got) != 1 || got[0].Type != notifyEmail {
		t.Errorf("alarms = %+v, want one email notification", got)
	}
}

// Proton knows only two kinds. An AUDIO alarm becomes a device notification,
// since a reminder that appears is closer to the request than none at all.
func TestUnknownActionBecomesADeviceAlarm(t *testing.T) {
	ics := strings.Replace(withAlarm, "ACTION:DISPLAY", "ACTION:AUDIO", 1)

	got := alarmsOf(parse(t, ics))

	if len(got) != 1 || got[0].Type != notifyDevice {
		t.Errorf("alarms = %+v, want one device notification", got)
	}
}

// An alarm without a trigger would never fire; sending it would promise a
// reminder that cannot happen.
func TestAlarmWithoutTriggerIsDropped(t *testing.T) {
	ics := strings.Replace(withAlarm, "TRIGGER:-PT15M\n", "", 1)

	if got := alarmsOf(parse(t, ics)); len(got) != 0 {
		t.Errorf("alarms = %+v, want none", got)
	}
}

func TestEventWithoutAlarmsCollectsNone(t *testing.T) {
	got := alarmsOf(parse(t, fullEvent))

	if len(got) != 0 {
		t.Errorf("alarms = %+v, want none", got)
	}

	// Not nil: the field is always sent, so that removing the last alarm on
	// an update clears it instead of leaving the old one in place.
	if got == nil {
		t.Error("alarms is nil, which would be omitted from the request")
	}
}

func TestAlarmsRenderBackAsValarm(t *testing.T) {
	lines := alarmLines([]notification{{Type: notifyDevice, Trigger: "-PT15M"}}, "Standup")

	joined := strings.Join(lines, "\r\n")

	for _, want := range []string{"BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER:-PT15M", "DESCRIPTION:Standup", "END:VALARM"} {
		if !strings.Contains(joined, want) {
			t.Errorf("rendered alarm is missing %q:\n%s", want, joined)
		}
	}
}

// RFC 5545 requires a DISPLAY alarm to carry a description, and an event with
// no summary still needs one.
func TestAlarmAlwaysHasADescription(t *testing.T) {
	joined := strings.Join(alarmLines([]notification{{Trigger: "-PT5M"}}, ""), "\r\n")

	if !strings.Contains(joined, "DESCRIPTION:") {
		t.Errorf("alarm has no description:\n%s", joined)
	}

	if strings.Contains(joined, "DESCRIPTION:\r\n") || strings.HasSuffix(joined, "DESCRIPTION:") {
		t.Errorf("alarm description is empty:\n%s", joined)
	}
}

// The whole point: what goes in comes back out.
func TestAlarmRoundTrip(t *testing.T) {
	event := parse(t, withAlarm)

	e := Event{Alarms: alarmsOf(event)}
	e.Properties = properties(pick(event, sharedEncrypted, false))

	ics := e.ICS()

	if !strings.Contains(ics, "BEGIN:VALARM") {
		t.Fatalf("the reminder did not survive:\n%s", ics)
	}

	if !strings.Contains(ics, "TRIGGER:-PT15M") {
		t.Errorf("the trigger did not survive:\n%s", ics)
	}

	// The alarm must sit inside the event, not beside it.
	if strings.Index(ics, "BEGIN:VALARM") > strings.Index(ics, "END:VEVENT") {
		t.Errorf("the alarm is outside the event:\n%s", ics)
	}
}

// An alarm set for a fixed moment has to become an offset before it is sent.
//
// Proton's Trigger field holds a duration and nothing else, so an absolute
// trigger stored verbatim is a reminder its own clients cannot read.
func TestAbsoluteTriggerBecomesRelative(t *testing.T) {
	for _, tc := range []struct {
		name    string
		trigger string
		want    string
	}{
		{"half an hour before", "20260930T083000Z", "-PT30M"},
		{"a day and a bit before", "20260929T070000Z", "-P1DT2H"},
		{"after the event starts", "20260930T091500Z", "PT15M"},
		{"exactly at the start", "20260930T090000Z", "-PT0S"},
		{"a whole week before", "20260923T090000Z", "-P7D"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ics := strings.Replace(withAlarm, "TRIGGER:-PT15M", "TRIGGER;VALUE=DATE-TIME:"+tc.trigger, 1)

			got := alarmsOf(parse(t, ics))

			if len(got) != 1 {
				t.Fatalf("collected %d alarms, want 1", len(got))
			}

			if got[0].Trigger != tc.want {
				t.Errorf("trigger = %q, want %q", got[0].Trigger, tc.want)
			}
		})
	}
}

// A relative trigger is Proton's own format and must go through untouched.
func TestRelativeTriggerIsLeftAlone(t *testing.T) {
	for _, trigger := range []string{"-PT15M", "PT1H", "-P1DT2H30M"} {
		ics := strings.Replace(withAlarm, "TRIGGER:-PT15M", "TRIGGER:"+trigger, 1)

		got := alarmsOf(parse(t, ics))

		if len(got) != 1 || got[0].Trigger != trigger {
			t.Errorf("trigger %q came back as %+v", trigger, got)
		}
	}
}

// An alarm we cannot place in time is dropped rather than guessed at. A
// reminder at the wrong moment is worse than one the user can see is gone.
func TestUnplaceableAbsoluteTriggerIsDropped(t *testing.T) {
	ics := strings.Replace(withAlarm, "TRIGGER:-PT15M", "TRIGGER;VALUE=DATE-TIME:not-a-time", 1)

	if got := alarmsOf(parse(t, ics)); len(got) != 0 {
		t.Errorf("alarms = %+v, want none", got)
	}
}

// Removing the alert in Apple's apps sends an alarm in 1976 that does
// nothing, which must not become a reminder decades early.
func TestAppleNoAlertIsNoReminder(t *testing.T) {
	none := strings.Replace(withAlarm, "ACTION:DISPLAY\nTRIGGER:-PT15M", "ACTION:NONE\nTRIGGER;VALUE=DATE-TIME:19760401T005545Z", 1)

	if got := alarmsOf(parse(t, none)); len(got) != 0 {
		t.Errorf("alarms = %v, want none", got)
	}
}

func TestAlarmsProtonRefusesAreDropped(t *testing.T) {
	alarms := func(triggers ...string) string {
		block := withAlarm[strings.Index(withAlarm, "BEGIN:VALARM"):strings.Index(withAlarm, "END:VEVENT")]

		var all strings.Builder
		for _, trigger := range triggers {
			all.WriteString(strings.Replace(block, "-PT15M", trigger, 1))
		}

		return strings.Replace(withAlarm, block, all.String(), 1)
	}

	for name, test := range map[string]struct{ in, want []string }{
		"the same twice":              {in: []string{"-P1D", "-PT1H", "-P1D"}, want: []string{"-P1D", "-PT1H"}},
		"the same, written otherwise": {in: []string{"-PT60M", "-PT1H"}, want: []string{"-PT60M"}},
		"before and after":            {in: []string{"-PT15M", "PT15M"}, want: []string{"-PT15M", "PT15M"}},
		"left of an alarm in 1976":    {in: []string{"-PT1H", "-P18066DT16H4M"}, want: []string{"-PT1H"}},
	} {
		got := []string{}
		for _, alarm := range alarmsOf(parse(t, alarms(test.in...))) {
			got = append(got, alarm.Trigger)
		}

		if !slices.Equal(got, test.want) {
			t.Errorf("%s: kept %v, want %v", name, got, test.want)
		}
	}
}

// Null and an empty list mean different things, and both have to survive the
// decoding.
func TestDefaultRemindersFollowTheEvent(t *testing.T) {
	var events []rawEvent
	if err := json.Unmarshal([]byte(`[
		{"Notifications": null, "FullDay": 0},
		{"Notifications": null, "FullDay": 1},
		{"Notifications": [], "FullDay": 0}
	]`), &events); err != nil {
		t.Fatal(err)
	}

	d := defaults{
		DefaultPartDayNotifications: []notification{{Type: notifyDevice, Trigger: "-PT15M"}},
		DefaultFullDayNotifications: []notification{{Type: notifyDevice, Trigger: "-PT15H"}},
	}

	if events[0].Notifications != nil || events[2].Notifications == nil {
		t.Fatal("null and an empty list were not told apart")
	}

	if got := d.of(&events[0]); got[0].Trigger != "-PT15M" {
		t.Errorf("timed event: %v", got)
	}

	if got := d.of(&events[1]); got[0].Trigger != "-PT15H" {
		t.Errorf("all-day event: %v", got)
	}
}

func TestFollowsDefaults(t *testing.T) {
	served := []notification{{Type: notifyDevice, Trigger: "-P1D"}, {Type: notifyEmail, Trigger: "-PT15M"}}

	for name, test := range map[string]struct {
		sent []notification
		want bool
	}{
		"unchanged":               {served, true},
		"spelled differently":     {[]notification{{Type: notifyDevice, Trigger: "-PT24H"}}, true},
		"moved":                   {[]notification{{Type: notifyDevice, Trigger: "-PT1H"}}, false},
		"one added":               {[]notification{{Type: notifyDevice, Trigger: "-P1D"}, {Type: notifyDevice, Trigger: "-PT5M"}}, false},
		"all removed":             {nil, false},
		"one that cannot be read": {[]notification{{Type: notifyDevice, Trigger: "soon"}}, false},
	} {
		if got := followsDefaults(test.sent, served); got != test.want {
			t.Errorf("%s: %v, want %v", name, got, test.want)
		}
	}
}
