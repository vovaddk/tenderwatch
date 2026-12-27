// Package ics writes calendars in the iCalendar format (RFC 5545).
package ics

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

type Event struct {
	UID         string // stays the same for ever, so an update replaces the event
	Start, End  time.Time
	Modified    time.Time
	Summary     string
	Description string
	URL         string
	Cancelled   bool
	Alarms      []time.Duration // before the start
}

// epoch keeps SEQUENCE, a 32-bit number, small.
var epoch = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)

// Calendar renders the events. All times are in UTC, which every calendar turns
// into the reader's own zone, so no time zone tables are needed.
func Calendar(name string, events []Event) string {
	var b strings.Builder
	line := func(s string) { fold(&b, s) }
	text := func(key, value string) { line(key + ":" + escape(value)) }
	line("BEGIN:VCALENDAR")
	line("VERSION:2.0")
	line("PRODID:-//tenderwatch//deadlines//EN")
	line("CALSCALE:GREGORIAN")
	line("METHOD:PUBLISH")
	text("X-WR-CALNAME", name)
	line("REFRESH-INTERVAL;VALUE=DURATION:PT1H")
	line("X-PUBLISHED-TTL:PT1H")
	for _, e := range events {
		line("BEGIN:VEVENT")
		text("UID", e.UID)
		line("DTSTAMP:" + stamp(e.Modified))
		line("LAST-MODIFIED:" + stamp(e.Modified))
		// Some programs ignore an update whose number did not grow.
		line(fmt.Sprintf("SEQUENCE:%d", max(0, int64(e.Modified.Sub(epoch)/time.Second))))
		line("DTSTART:" + stamp(e.Start))
		line("DTEND:" + stamp(e.End))
		text("SUMMARY", e.Summary)
		if e.Description != "" {
			text("DESCRIPTION", e.Description)
		}
		if e.URL != "" {
			line("URL:" + e.URL)
		}
		line("TRANSP:TRANSPARENT")
		if e.Cancelled {
			line("STATUS:CANCELLED")
		} else {
			line("STATUS:CONFIRMED")
			for _, a := range e.Alarms {
				line("BEGIN:VALARM")
				line("ACTION:DISPLAY")
				text("DESCRIPTION", e.Summary)
				line(fmt.Sprintf("TRIGGER:-PT%dM", int(a/time.Minute)))
				line("END:VALARM")
			}
		}
		line("END:VEVENT")
	}
	line("END:VCALENDAR")
	return b.String()
}

func stamp(t time.Time) string { return t.UTC().Format("20060102T150405Z") }

var escaper = strings.NewReplacer(`\`, `\\`, ";", `\;`, ",", `\,`, "\r\n", `\n`, "\n", `\n`, "\r", `\n`)

// escape also drops the other control characters. A raw line break in a tender
// title could otherwise end the property and start one of the buyer's choice.
func escape(s string) string {
	return strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f || r == utf8.RuneError {
			return -1
		}
		return r
	}, escaper.Replace(s))
}

// fold breaks lines longer than 75 octets, never inside a character.
func fold(b *strings.Builder, s string) {
	limit := 75
	for len(s) > limit {
		cut := limit
		for !utf8.RuneStart(s[cut]) {
			cut--
		}
		b.WriteString(s[:cut] + "\r\n ")
		s = s[cut:]
		limit = 74 // the space that opens a continuation counts too
	}
	b.WriteString(s + "\r\n")
}
