package calendar

import (
	"slices"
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
func timesOf(event *ical.Event, name string) []int64 {
	var out []int64

	for _, prop := range event.Props[name] {
		for _, value := range strings.Split(prop.Value, ",") {
			one := prop
			one.Value = value

			when, ok := absoluteTime(&one)
			if !ok {
				continue
			}

			out = append(out, when.Unix())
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
