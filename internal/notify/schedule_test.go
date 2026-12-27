package notify

import (
	"testing"
	"time"
	_ "time/tzdata"
)

var kyiv = func() *time.Location {
	l, err := time.LoadLocation("Europe/Kyiv")
	if err != nil {
		panic(err)
	}
	return l
}()

func clock(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, kyiv)
	if err != nil {
		panic(err)
	}
	return t
}

func TestPlan(t *testing.T) {
	night := Schedule{QuietFrom: 22 * 60, QuietTo: 8 * 60, Loc: kyiv}
	lunch := Schedule{QuietFrom: 13 * 60, QuietTo: 14 * 60, Loc: kyiv}
	digest := Schedule{Digest: true, DigestAt: 9 * 60, QuietFrom: 22 * 60, QuietTo: 8 * 60, Loc: kyiv}
	early := Schedule{Digest: true, DigestAt: 6 * 60, QuietFrom: 22 * 60, QuietTo: 8 * 60, Loc: kyiv}
	always := Schedule{Loc: kyiv}
	cases := []struct {
		name     string
		s        Schedule
		now      string
		delivery string
		due      string
	}{
		{"daytime", night, "2026-12-24 12:00", "single", "2026-12-24 12:00"},
		{"evening", night, "2026-12-24 23:00", "digest", "2026-12-25 08:00"},
		{"after midnight", night, "2026-12-25 03:00", "digest", "2026-12-25 08:00"},
		{"quiet starts", night, "2026-12-24 22:00", "digest", "2026-12-25 08:00"},
		{"quiet ends", night, "2026-12-25 08:00", "single", "2026-12-25 08:00"},
		{"quiet within a day", lunch, "2026-12-24 13:30", "digest", "2026-12-24 14:00"},
		{"no quiet hours", always, "2026-12-24 03:00", "single", "2026-12-24 03:00"},
		{"digest today", digest, "2026-12-24 07:00", "digest", "2026-12-24 09:00"},
		{"digest tomorrow", digest, "2026-12-24 09:00", "digest", "2026-12-25 09:00"},
		{"digest hour is quiet", early, "2026-12-24 12:00", "digest", "2026-12-25 08:00"},
		{"digest hour is quiet, today is still ahead", early, "2026-12-24 07:30", "digest", "2026-12-24 08:00"},
		{"clocks go back", night, "2026-10-24 23:00", "digest", "2026-10-25 08:00"},
		{"clocks go forward", night, "2026-03-28 23:00", "digest", "2026-03-29 08:00"},
	}
	for _, c := range cases {
		delivery, due := c.s.Plan(clock(c.now))
		if delivery != c.delivery || !due.Equal(clock(c.due)) {
			t.Errorf("%s: got %s at %s, want %s at %s", c.name, delivery, due, c.delivery, c.due)
		}
	}
}

func TestRemind(t *testing.T) {
	night := Schedule{QuietFrom: 22 * 60, QuietTo: 8 * 60, Loc: kyiv}
	offsets := []int{3 * 24 * 60, 24 * 60, 3 * 60}
	const long = "2026-12-01 00:00"
	cases := []struct {
		name, now, deadline, since string
		want                       int // 0: nothing
	}{
		{"too early", "2026-12-20 12:00", "2026-12-24 15:00", long, 0},
		{"three days", "2026-12-21 15:00", "2026-12-24 15:00", long, 3 * 24 * 60},
		{"one day", "2026-12-23 16:00", "2026-12-24 15:00", long, 24 * 60},
		{"after an outage only the nearest", "2026-12-24 13:00", "2026-12-24 15:00", long, 3 * 60},
		{"deadline passed", "2026-12-24 15:00", "2026-12-24 15:00", long, 0},
		{"taken with five hours left", "2026-12-24 10:00", "2026-12-24 15:00", "2026-12-24 10:00", 0},
		{"and three hours before", "2026-12-24 12:00", "2026-12-24 15:00", "2026-12-24 10:00", 3 * 60},
		{"falls into the night, not yet", "2026-12-24 21:49", "2026-12-25 10:00", "2026-12-24 20:00", 0},
		{"falls into the night, sent before it", "2026-12-24 21:50", "2026-12-25 10:00", "2026-12-24 20:00", 3 * 60},
	}
	for _, c := range cases {
		got, due := night.Remind(clock(c.now), clock(c.deadline), clock(c.since), offsets)
		if due != (c.want > 0) || due && got != c.want {
			t.Errorf("%s: got %d (%v), want %d", c.name, got, due, c.want)
		}
	}
}
