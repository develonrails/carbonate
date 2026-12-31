package calendar

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"os"
	"slices"
	"time"

	"github.com/emersion/go-ical"

	"github.com/develonrails/carbonate/internal/proton"
)

// storedEvent reads back the event Proton holds.
func storedEvent(existing *rawEvent, keys *proton.CalendarKeys) (*ical.Event, error) {
	decoded, err := decode(*existing, keys.CalKR, keys.AddrKR)
	if err != nil {
		return nil, err
	}

	return parseEvent(decoded.ICS())
}

// updatedGuests names the guests who were already invited and now have to hear
// that the meeting changed, and settles what their answers are.
//
// They hear of what they can see: the time, the title, the place. A new
// reminder or colour is nobody else's business, and neither is a meeting that
// is over. This is what Proton's web client does too.
func updatedGuests(event *ical.Event, existing *rawEvent, keys *proton.CalendarKeys, now time.Time) []string {
	if existing == nil || len(existing.Attendees) == 0 {
		return nil
	}

	stored, err := storedEvent(existing, keys)
	if err != nil {
		fmt.Fprintf(os.Stderr, "carbonate: could not read the stored event, so its guests will not be told what changed: %v\n", err)

		return nil
	}

	moved := !sameTimes(event, stored)
	tell := (moved || !sameDetails(event, stored)) && !(isOver(event, now) && isOver(stored, now))

	staying := keepAnswers(event, stored, keys.Email, tell && moved && TellsGuests())
	if !tell {
		return nil
	}

	return staying
}

// keepAnswers writes the answers Proton has onto the guests an event keeps,
// with the token it files them under, and returns those guests.
//
// A client sends back the answers it last saw, and someone may have accepted
// since; writing the old one would undo that. An answer to a time that is no
// longer the time is worth nothing, though, so reset asks everyone again.
func keepAnswers(event, stored *ical.Event, self string, reset bool) []string {
	invited := make(map[string]ical.Params)
	for _, field := range stored.Props["ATTENDEE"] {
		invited[canonicalAddress(field.Value)] = field.Params
	}

	var out []string

	for i := range event.Props["ATTENDEE"] {
		field := &event.Props["ATTENDEE"][i]
		address := normaliseAddress(field.Value)

		before, ok := invited[canonicalAddress(address)]
		if !ok || address == normaliseAddress(self) {
			continue
		}

		if field.Params == nil {
			field.Params = ical.Params{}
		}

		answer := before.Get("PARTSTAT")
		if reset || answer == "" {
			answer = partstatName(statusNeedsAction)
		}

		field.Params.Set("PARTSTAT", answer)

		if token := before.Get("X-PM-TOKEN"); token != "" {
			field.Params.Set("X-PM-TOKEN", token)
		}

		if !slices.Contains(out, address) {
			out = append(out, address)
		}
	}

	return out
}

// cancellation is word that a meeting is off, and who has to hear it.
type cancellation struct {
	event  *ical.Event
	guests []string
}

// cancellations says who to tell that a meeting is deleted: every guest of it,
// once, unless it is over or was never ours to call off.
//
// events is a series with its exceptions. A guest of the series is told of the
// series only, and one who was invited to a single occurrence of that one.
func cancellations(events []rawEvent, keys *proton.CalendarKeys, now time.Time) []cancellation {
	events = slices.Clone(events)
	slices.SortFunc(events, func(a, b rawEvent) int { return cmp.Compare(a.RecurrenceID, b.RecurrenceID) })

	var out []cancellation

	told := map[string]bool{normaliseAddress(keys.Email): true}

	for i := range events {
		existing := &events[i]
		if len(existing.Attendees) == 0 || isInvitation(existing) {
			continue
		}

		event, err := storedEvent(existing, keys)
		if err != nil {
			fmt.Fprintf(os.Stderr, "carbonate: could not read the event being deleted, so its guests will not be told: %v\n", err)

			continue
		}

		if hostedByAnother(event, keys) || isOver(event, now) {
			continue
		}

		var guests []string

		for _, field := range event.Props["ATTENDEE"] {
			if address := normaliseAddress(field.Value); !told[address] {
				told[address] = true

				guests = append(guests, address)
			}
		}

		if len(guests) == 0 {
			continue
		}

		if n, err := storedSequence(existing); err == nil {
			setSequence(event, n+1)
		}

		withoutZones(event)

		out = append(out, cancellation{event: event, guests: guests})
	}

	return out
}

// inAnotherCalendar reports whether the account holds an event in a calendar
// besides this one. A client moves an event by saving it in the one and
// deleting it from the other, and nobody should hear that it is off.
func inAnotherCalendar(ctx context.Context, conn *proton.Conn, calendarID, uid string) (bool, error) {
	calendars, err := List(ctx, conn)
	if err != nil {
		return false, err
	}

	for _, other := range calendars {
		if other.ID == calendarID {
			continue
		}

		var res struct{ Events []struct{ ID string } }

		if err := conn.Get(ctx, "/calendar/v1/"+other.ID+"/events?Page=0&PageSize=1&UID="+url.QueryEscape(uid), &res); err != nil {
			return false, fmt.Errorf("looking for the event in another calendar: %w", err)
		}

		if len(res.Events) > 0 {
			return true, nil
		}
	}

	return false, nil
}

// withoutZones writes an event's times in UTC. Proton does not keep what a
// time zone is, and an invitation may not name one without saying.
//
// The rule goes, as it means something else in UTC. A cancellation needs none:
// it is off, whenever it was.
func withoutZones(event *ical.Event) {
	for _, name := range []string{"RRULE", "RDATE", "EXDATE"} {
		delete(event.Props, name)
	}

	for _, name := range []string{"DTSTART", "DTEND", "RECURRENCE-ID"} {
		prop := event.Props.Get(name)
		if prop == nil || prop.Params.Get("TZID") == "" {
			continue
		}

		if when, ok := absoluteTime(prop); ok {
			event.Props.Set(&ical.Prop{Name: name, Value: utc(when)})
		}
	}
}

func utc(when time.Time) string {
	return when.UTC().Format("20060102T150405Z")
}

// isOver reports whether the last of an event has ended. One that cannot be
// read is not: telling guests too much is better than leaving them waiting.
func isOver(event *ical.Event, now time.Time) bool {
	start, err := event.DateTimeStart(time.UTC)
	if err != nil || start.IsZero() {
		return false
	}

	end, err := event.DateTimeEnd(time.UTC)
	if err != nil {
		return false
	}

	occurrences, err := event.RecurrenceSet(time.UTC)
	if err != nil {
		return false
	}

	if occurrences == nil {
		return end.Before(now)
	}

	return occurrences.After(now.Add(-end.Sub(start)), true).IsZero()
}
