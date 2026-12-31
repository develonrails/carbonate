package calendar

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/emersion/go-ical"

	"github.com/develonrails/carbonate/internal/proton"
)

// ErrNotOrganizer refuses a change to an event someone else organises.
//
// carbonate writes every event as its organiser, so letting one through would
// make the account the organiser of somebody else's meeting. An answer is
// refused as well: Proton's apps send one by mail, and carbonate does not.
var ErrNotOrganizer = errors.New("someone else organises this event, so only its reminders can be changed here; answer it in Proton's own apps")

// isInvitation reports whether an event is an invitation from someone else.
func isInvitation(event *rawEvent) bool {
	return event != nil && event.IsOrganizer == 0 && len(event.Attendees) > 0
}

// checkInvitation refuses a write that changes more of an invitation than its
// reminders, which are the account's own.
func checkInvitation(sent *ical.Event, existing, series *rawEvent, keys *proton.CalendarKeys) error {
	if !isInvitation(existing) {
		// An invitation added to the calendar by hand, from a mail say. Its
		// guests would be invited all over again, by us.
		if hostedByAnother(sent, keys) {
			return ErrNotOrganizer
		}

		// An occurrence of an invitation changed for the first time.
		if existing == nil && isInvitation(series) {
			return ErrNotOrganizer
		}

		return nil
	}

	stored, err := storedEvent(existing, keys)
	if err != nil {
		return err
	}

	if !sameMeeting(sent, stored, keys.Addresses) {
		return ErrNotOrganizer
	}

	return nil
}

// hostedByAnother reports whether an event with guests names an organiser who
// is none of the account's addresses.
func hostedByAnother(event *ical.Event, keys *proton.CalendarKeys) bool {
	organizer := event.Props.Get("ORGANIZER")
	if len(event.Props["ATTENDEE"]) == 0 || organizer == nil || strings.TrimSpace(organizer.Value) == "" {
		return false
	}

	return !slices.ContainsFunc(keys.Addresses, func(address string) bool {
		return canonicalAddress(address) == canonicalAddress(organizer.Value)
	})
}

// putReminders changes the reminders of an event and nothing else, which is
// how Proton's apps do it for an invitation.
func putReminders(ctx context.Context, conn *proton.Conn, calendarID string, event *rawEvent, notifications []notification) error {
	body := struct {
		Notifications []notification
		Color         *string
	}{notifications, event.Color}

	var res struct{ Code int }

	if err := conn.Put(ctx, "/calendar/v1/"+calendarID+"/events/"+event.ID+"/personal", body, &res); err != nil {
		return fmt.Errorf("changing the reminders of an invitation: %w", err)
	}

	if res.Code != codeOK {
		return fmt.Errorf("Proton refused the reminders of an invitation (code %d)", res.Code)
	}

	return nil
}

// sameMeeting reports whether two versions of an event agree on everything
// its guests can see, on who is coming, and on the answer of the account,
// whose addresses are own. Clients rewrite the rest freely.
func sameMeeting(a, b *ical.Event, own []string) bool {
	return sameTimes(a, b) && sameDetails(a, b) && maps.Equal(repliesOf(a, own), repliesOf(b, own))
}

// sameDetails reports whether the rest of what guests can see is the same. An
// occurrence that is dropped is part of it: nobody has to answer again for
// that.
func sameDetails(a, b *ical.Event) bool {
	for _, name := range []string{"SUMMARY", "DESCRIPTION", "LOCATION"} {
		if textOf(a, name) != textOf(b, name) {
			return false
		}
	}

	for _, name := range []string{"RECURRENCE-ID", "EXDATE"} {
		if !slices.Equal(timesOf(a, name), timesOf(b, name)) {
			return false
		}
	}

	return true
}

// unescaped undoes the escaping of text. go-ical's own Text stops at a comma
// that was not escaped, which would hide a change behind it.
var unescaped = strings.NewReplacer(`\\`, `\`, `\,`, ",", `\;`, ";", `\n`, "\n", `\N`, "\n")

func textOf(event *ical.Event, name string) string {
	prop := event.Props.Get(name)
	if prop == nil {
		return ""
	}

	return strings.TrimSpace(unescaped.Replace(prop.Value))
}

// notOurs stands in for the answer of a guest who is not the account.
const notOurs = -1

// repliesOf names every guest, with the answer of those who are the account.
//
// Another guest's answer is not the account's to change, and a client sends
// back the answers it last saw. Comparing those would refuse a new reminder
// whenever someone else had answered since the client last synced.
func repliesOf(event *ical.Event, own []string) map[string]int {
	ours := make(map[string]bool, len(own))
	for _, address := range own {
		ours[canonicalAddress(address)] = true
	}

	out := make(map[string]int)

	for i := range event.Props["ATTENDEE"] {
		field := &event.Props["ATTENDEE"][i]
		address := canonicalAddress(field.Value)

		if ours[address] {
			out[address] = partstat(field)
		} else {
			out[address] = notOurs
		}
	}

	return out
}
