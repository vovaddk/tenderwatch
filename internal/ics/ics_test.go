package ics

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func unfold(s string) string { return strings.ReplaceAll(s, "\r\n ", "") }

func TestCalendar(t *testing.T) {
	end := time.Date(2026, 12, 28, 16, 0, 0, 0, time.UTC)
	out := Calendar("Строки", []Event{{
		UID: "1@tenderwatch", Start: end.Add(-30 * time.Minute), End: end, Modified: end.AddDate(0, 0, -3),
		Summary:     strings.Repeat("Папір офісний; формат А4, 80 г/м² ", 6),
		Description: "a\\b\nATTENDEE:x\r\nBEGIN:VEVENT\rEND:VEVENT\x00\x07",
		Alarms:      []time.Duration{24 * time.Hour},
	}})
	if !strings.HasSuffix(out, "END:VCALENDAR\r\n") || strings.Contains(strings.ReplaceAll(out, "\r\n", ""), "\n") {
		t.Fatal("every line must end with CRLF")
	}
	for l := range strings.SplitSeq(out, "\r\n") {
		if len(l) > 75 || !utf8.ValidString(l) {
			t.Errorf("bad line, %d octets: %q", len(l), l)
		}
	}
	flat := unfold(out)
	for _, want := range []string{
		"DTSTART:20261228T153000Z\r\n", "DTEND:20261228T160000Z\r\n", "TRIGGER:-PT1440M\r\n",
		`SUMMARY:Папір офісний\; формат А4\, 80 г/м² `,
		`DESCRIPTION:a\\b\nATTENDEE:x\nBEGIN:VEVENT\nEND:VEVENT` + "\r\n",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("no %q in\n%s", want, flat)
		}
	}
	if strings.Count(flat, "\r\nBEGIN:VEVENT\r\n") != 1 {
		t.Error("a line break in a text started a new event")
	}
}

func TestCancelledHasNoAlarm(t *testing.T) {
	out := Calendar("x", []Event{{UID: "1", Cancelled: true, Alarms: []time.Duration{time.Hour}, Modified: epoch.Add(time.Hour)}})
	if !strings.Contains(out, "STATUS:CANCELLED") || strings.Contains(out, "VALARM") || !strings.Contains(out, "SEQUENCE:3600\r\n") {
		t.Error(out)
	}
}
