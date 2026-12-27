package calendar

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-ical"

	"github.com/develonrails/carbonate/internal/proton"
)

// utcZones are the names of UTC as a time zone. Proton takes none but the
// first, and an event kept in UTC needs no name at all.
var utcZones = []string{
	"UTC", "Etc/UTC", "Etc/UCT", "Etc/Universal", "Etc/Zulu", "UCT", "Universal", "Zulu",
	"GMT", "GMT0", "Etc/GMT", "Etc/GMT0", "Etc/GMT+0", "Etc/GMT-0", "Etc/Greenwich", "Greenwich",
}

func isUTC(zone string) bool {
	return slices.ContainsFunc(utcZones, func(name string) bool { return strings.EqualFold(name, zone) })
}

// localise writes the times of an event in a way Proton takes.
//
// It refuses UTC under the names above, and a time in no time zone at all,
// which means the same hour wherever one is. Calendars hold both, and a client
// that imports one stops at the first event refused. The hour in no time zone
// is taken for one in the account's own, as Proton's web client does with a
// file that names none. home returns that, and is only asked when needed.
func localise(event *ical.Event, home func() (string, error)) error {
	for _, name := range []string{"DTSTART", "DTEND", "RECURRENCE-ID", "EXDATE", "RDATE"} {
		for i := range event.Props[name] {
			prop := &event.Props[name][i]

			if !strings.Contains(prop.Value, "T") || strings.HasSuffix(prop.Value, "Z") {
				continue
			}

			zone := prop.Params.Get("TZID")
			if zone == "" {
				var err error
				if zone, err = home(); err != nil {
					return fmt.Errorf("the event is in no time zone, and that of the account is unknown: %w", err)
				}
			}

			params := ical.Params{}
			for key, values := range prop.Params {
				if key != "TZID" {
					params[key] = values
				}
			}

			if isUTC(zone) {
				prop.Value = strings.ReplaceAll(prop.Value, ",", "Z,") + "Z"
			} else {
				params.Set("TZID", zone)
			}

			prop.Params = params
		}
	}

	return localiseRule(event)
}

// localiseRule writes the end of a rule in UTC, as it has to be once the event
// is in a time zone or in UTC (RFC 5545 §3.3.10).
func localiseRule(event *ical.Event) error {
	rule, start := event.Props.Get("RRULE"), event.Props.Get("DTSTART")
	if rule == nil || start == nil || !strings.Contains(start.Value, "T") {
		return nil
	}

	parts := strings.Split(rule.Value, ";")

	for i, part := range parts {
		until, ok := strings.CutPrefix(strings.ToUpper(part), "UNTIL=")
		if !ok || !strings.Contains(until, "T") || strings.HasSuffix(until, "Z") {
			continue
		}

		zone := time.UTC

		if name := start.Params.Get("TZID"); name != "" {
			var err error
			if zone, err = time.LoadLocation(name); err != nil {
				return fmt.Errorf("the rule ends in an unknown time zone: %w", err)
			}
		}

		when, err := time.ParseInLocation("20060102T150405", until, zone)
		if err != nil {
			return fmt.Errorf("the rule ends at %q, which is no time: %w", until, err)
		}

		parts[i] = "UNTIL=" + when.UTC().Format("20060102T150405Z")
	}

	rule.Value = strings.Join(parts, ";")

	return nil
}

// homeZone returns the time zone the account is set to.
func homeZone(ctx context.Context, conn *proton.Conn) (string, error) {
	var res struct {
		CalendarUserSettings struct{ PrimaryTimezone string }
	}

	if err := conn.Get(ctx, "/calendar/v1/user-settings", &res); err != nil {
		return "", err
	}

	if res.CalendarUserSettings.PrimaryTimezone == "" {
		return "", fmt.Errorf("Proton did not say")
	}

	return res.CalendarUserSettings.PrimaryTimezone, nil
}
