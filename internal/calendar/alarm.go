package calendar

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-ical"

	"github.com/develonrails/carbonate/internal/proton"
)

// Proton does not keep reminders in an iCalendar part. They travel as a
// separate Notifications field on the event, beside the encrypted cards, so
// the split that handles properties never sees a VALARM.
//
// Type is Proton's notification kind; Trigger is the iCalendar TRIGGER value
// verbatim, such as "-PT15M".
type notification struct {
	Type    int    `json:"Type"`
	Trigger string `json:"Trigger"`
}

// Proton's notification kinds.
const (
	notifyEmail  = 0
	notifyDevice = 1
)

// furthestAlarm is how far from the event its reminder may be. Proton's web
// client leaves out those of 7000 days and more.
const furthestAlarm = 7000 * 24 * time.Hour

// alarmsOf turns the VALARM children of an event into Proton notifications.
//
// An alarm with no trigger is meaningless and is dropped rather than sent as
// a reminder that would never fire. So are the second of two that are the same,
// and one decades away, which is what is left of the alarm in 1976 below once
// another server has rewritten it. Proton refuses the whole event for either.
func alarmsOf(event *ical.Event) []notification {
	type kindAndOffset struct {
		kind   int
		offset time.Duration
	}

	out, seen := []notification{}, map[kindAndOffset]bool{}

	for _, child := range event.Children {
		if !strings.EqualFold(child.Name, ical.CompAlarm) {
			continue
		}

		// How Apple's apps say "no alert": an alarm in 1976 that does nothing.
		if action := child.Props.Get("ACTION"); action != nil && strings.EqualFold(strings.TrimSpace(action.Value), "NONE") {
			continue
		}

		prop := child.Props.Get("TRIGGER")
		if prop == nil || strings.TrimSpace(prop.Value) == "" {
			continue
		}

		trigger := strings.TrimSpace(prop.Value)

		if !isDuration(trigger) {
			relative, ok := relativeTrigger(prop, event)
			if !ok {
				continue
			}

			trigger = relative
		}

		kind := notificationType(child.Props.Get("ACTION"))

		if offset, err := (&ical.Prop{Name: "TRIGGER", Value: trigger, Params: ical.Params{}}).Duration(); err == nil {
			if offset.Abs() >= furthestAlarm || seen[kindAndOffset{kind, offset}] {
				continue
			}

			seen[kindAndOffset{kind, offset}] = true
		}

		out = append(out, notification{Type: kind, Trigger: trigger})
	}

	return out
}

// isDuration reports whether a TRIGGER value is an offset rather than a
// moment in time. RFC 5545 allows either; Proton stores only the first.
func isDuration(trigger string) bool {
	return strings.HasPrefix(trigger, "P") ||
		strings.HasPrefix(trigger, "-P") ||
		strings.HasPrefix(trigger, "+P")
}

// relativeTrigger converts an alarm set for a fixed moment into the offset
// from the event's start that Proton stores.
//
// Proton has nowhere to keep an absolute trigger: the Trigger field is a
// duration, and sending a date-time would store a reminder its own clients
// cannot read. Its web app converts the same way before writing
// (absoluteToRelativeTrigger), to the same resolution of whole minutes.
//
// An alarm whose moment, or whose event's start, cannot be read is dropped.
// A reminder at the wrong time is worse than one the user can see is
// missing, and a start in an unknown time zone cannot be subtracted from
// anything honestly.
func relativeTrigger(trigger *ical.Prop, event *ical.Event) (string, bool) {
	when, ok := absoluteTime(trigger)
	if !ok {
		return "", false
	}

	start := event.Props.Get("DTSTART")
	if start == nil {
		return "", false
	}

	from, ok := absoluteTime(start)
	if !ok {
		return "", false
	}

	return durationString(int(from.Sub(when).Minutes())), true
}

// absoluteTime reads a property as a moment in time, resolving TZID where
// there is one and treating a floating value as UTC.
func absoluteTime(prop *ical.Prop) (time.Time, bool) {
	when, err := prop.DateTime(time.UTC)
	if err != nil {
		return time.Time{}, false
	}

	return when, true
}

// durationString renders minutes before an event as an iCalendar duration.
//
// Positive minutes mean the alarm comes before the start, which is a
// negative duration — the sign convention Proton uses as well.
//
// Whole weeks are rendered as days rather than with a week component.
// Proton's own conversion emits weeks and days together, which RFC 5545
// does not allow in one duration; the offset is identical either way, and
// the days-only form is the one every client can read.
func durationString(minutes int) string {
	sign := ""
	if minutes >= 0 {
		sign = "-"
	}

	if minutes < 0 {
		minutes = -minutes
	}

	days, hours, mins := minutes/(24*60), minutes%(24*60)/60, minutes%60

	if days == 0 && hours == 0 && mins == 0 {
		return sign + "PT0S"
	}

	out := sign + "P"

	if days > 0 {
		out += strconv.Itoa(days) + "D"
	}

	if hours > 0 || mins > 0 {
		out += "T"

		if hours > 0 {
			out += strconv.Itoa(hours) + "H"
		}

		if mins > 0 {
			out += strconv.Itoa(mins) + "M"
		}
	}

	return out
}

// defaults are the reminders of an event that has none of its own.
type defaults struct {
	DefaultPartDayNotifications []notification
	DefaultFullDayNotifications []notification
}

// of returns the defaults that apply to an event.
func (d defaults) of(event *rawEvent) []notification {
	if event.FullDay {
		return d.DefaultFullDayNotifications
	}

	return d.DefaultPartDayNotifications
}

func fetchDefaults(ctx context.Context, conn *proton.Conn, calendarID string) (defaults, error) {
	var res struct{ CalendarSettings defaults }

	if err := conn.Get(ctx, "/calendar/v1/"+calendarID+"/settings", &res); err != nil {
		return defaults{}, fmt.Errorf("fetching the default reminders: %w", err)
	}

	return res.CalendarSettings, nil
}

// applyDefaults fills in the reminders of events that follow the calendar's
// defaults, which Proton marks with null. An empty list is not the same: it
// is an event whose reminders were all removed.
//
// A client knows nothing of Proton's defaults, so it has to be told what they
// come to, or the event never alerts anyone there. Not knowing them costs the
// reminders and not the calendar.
func applyDefaults(ctx context.Context, conn *proton.Conn, calendarID string, events []rawEvent) {
	if !slices.ContainsFunc(events, func(e rawEvent) bool { return e.Notifications == nil }) {
		return
	}

	d, err := fetchDefaults(ctx, conn, calendarID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "carbonate: events on the default reminders are served without any: %v\n", err)

		return
	}

	for i := range events {
		if events[i].Notifications == nil {
			events[i].Notifications = d.of(&events[i])
		}
	}
}

// followsDefaults reports whether reminders a client sent back are still the
// defaults it was served. Only those for the device count: a client may drop
// the ones that send mail, which it can do nothing with.
func followsDefaults(sent, served []notification) bool {
	a, ok := deviceOffsets(sent)
	b, okServed := deviceOffsets(served)

	return ok && okServed && slices.Equal(a, b)
}

// deviceOffsets returns when the device is alerted, relative to the start of
// the event. Two spellings of one duration count as the same.
func deviceOffsets(notifications []notification) ([]time.Duration, bool) {
	var out []time.Duration

	for _, n := range notifications {
		if n.Type != notifyDevice {
			continue
		}

		offset, err := (&ical.Prop{Name: "TRIGGER", Value: n.Trigger, Params: ical.Params{}}).Duration()
		if err != nil {
			return nil, false
		}

		out = append(out, offset)
	}

	slices.Sort(out)

	return out, true
}

// notificationType maps an iCalendar alarm action onto Proton's kinds.
//
// Proton knows only "email me" and "tell the device", so AUDIO and anything
// unrecognised become a device notification: a reminder that shows up is
// closer to what was asked for than none at all.
func notificationType(action *ical.Prop) int {
	if action != nil && strings.EqualFold(strings.TrimSpace(action.Value), "EMAIL") {
		return notifyEmail
	}

	return notifyDevice
}

// alarmLines renders Proton's notifications back as VALARM components.
//
// summary becomes the alarm's description, which RFC 5545 requires for a
// DISPLAY alarm and which is what a client shows when it fires.
func alarmLines(notifications []notification, summary string) []string {
	if summary == "" {
		summary = "Reminder"
	}

	var out []string

	for _, n := range notifications {
		if strings.TrimSpace(n.Trigger) == "" {
			continue
		}

		action := "DISPLAY"
		if n.Type == notifyEmail {
			action = "EMAIL"
		}

		out = append(out,
			"BEGIN:VALARM",
			"ACTION:"+action,
			"TRIGGER:"+n.Trigger,
			"DESCRIPTION:"+summary,
			"END:VALARM",
		)
	}

	return out
}
