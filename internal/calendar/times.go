package calendar

import (
	"slices"
	"strconv"
	"strings"

	"github.com/emersion/go-ical"
)

// sameTimes reports whether two versions of an event are held at the same
// times, which is what an answer to it was about.
func sameTimes(a, b *ical.Event) bool {
	return slices.Equal(timesOf(a, "DTSTART"), timesOf(b, "DTSTART")) &&
		slices.Equal(timesOf(a, "DTEND"), timesOf(b, "DTEND")) &&
		slices.Equal(ruleOf(a), ruleOf(b))
}

// timesOf returns the moments a property names, in order and once each, so
// that neither the time zone it is written in nor its layout matters.
//
// A value that cannot be placed, such as one in a zone Go does not know, is
// kept as it is written. Left out, a change to it would go unseen, and with
// it the SEQUENCE Proton wants raised for new times and the word to guests.
func timesOf(event *ical.Event, name string) []string {
	var out []string

	for _, prop := range event.Props[name] {
		for _, value := range strings.Split(prop.Value, ",") {
			one := prop
			one.Value = value

			if when, ok := absoluteTime(&one); ok {
				out = append(out, strconv.FormatInt(when.Unix(), 10))

				continue
			}

			out = append(out, prop.Params.Get("TZID")+":"+strings.TrimSpace(value))
		}
	}

	slices.Sort(out)

	return slices.Compact(out)
}

func ruleOf(event *ical.Event) []string {
	prop := event.Props.Get("RRULE")
	if prop == nil {
		return nil
	}

	parts := strings.Split(strings.ToUpper(strings.TrimSpace(prop.Value)), ";")
	slices.Sort(parts)

	return parts
}
