// Package notify plans, words and sends Telegram messages.
package notify

import "time"

// Schedule is the part of a channel's settings that decides when to speak.
// Times of day are minutes after midnight in Loc.
type Schedule struct {
	Digest    bool
	DigestAt  int
	QuietFrom int
	QuietTo   int
	Loc       *time.Location
}

// beforeQuiet leaves the planner, which wakes up every minute, time to speak
// before the quiet hours begin.
const beforeQuiet = 10 * time.Minute

func at(day time.Time, minutes int) time.Time {
	return time.Date(day.Year(), day.Month(), day.Day(), minutes/60, minutes%60, 0, 0, day.Location())
}

// Quiet returns the quiet period around the moment, if there is one.
func (s Schedule) Quiet(now time.Time) (from, to time.Time, quiet bool) {
	if s.QuietFrom == s.QuietTo {
		return
	}
	local := now.In(s.Loc)
	// The period that covers "now" began either today or yesterday.
	for _, back := range []int{0, -1} {
		day := local.AddDate(0, 0, back)
		from, to = at(day, s.QuietFrom), at(day, s.QuietTo)
		if s.QuietTo < s.QuietFrom {
			to = at(day.AddDate(0, 0, 1), s.QuietTo)
		}
		if !local.Before(from) && local.Before(to) {
			return from, to, true
		}
	}
	return time.Time{}, time.Time{}, false
}

func (s Schedule) nextDigest(now time.Time) time.Time {
	local := now.In(s.Loc)
	for day := -1; ; day++ {
		next := at(local.AddDate(0, 0, day), s.DigestAt)
		// A digest hour inside the quiet hours waits for their end, so
		// yesterday's one may still be ahead.
		if _, to, quiet := s.Quiet(next); quiet {
			next = to
		}
		if next.After(local) {
			return next
		}
	}
}

// Plan says how and when an event found now should be delivered. Events of the
// quiet hours are collected and go out as one summary when those hours end.
func (s Schedule) Plan(now time.Time) (delivery string, due time.Time) {
	if s.Digest {
		return "digest", s.nextDigest(now)
	}
	if _, to, quiet := s.Quiet(now); quiet {
		return "digest", to
	}
	return "single", now
}

// Remind decides whether a deadline reminder is due. offsets are minutes before
// the deadline; since is when the tender entered its present state on the board.
//
// Only the nearest passed offset counts, so after a long outage one reminder is
// sent and not three. Offsets that had passed before since are skipped: a person
// who takes a tender with five hours left knows about those five hours. A
// reminder that falls into the quiet hours is sent before them, because a late
// one is useless.
func (s Schedule) Remind(now, deadline, since time.Time, offsets []int) (offset int, due bool) {
	if !deadline.After(now) {
		return 0, false
	}
	best := -1
	for _, o := range offsets {
		when := deadline.Add(-time.Duration(o) * time.Minute)
		if !when.After(since) {
			continue
		}
		if from, _, quiet := s.Quiet(when); quiet {
			when = from.Add(-beforeQuiet)
		}
		if !when.After(now) && (best < 0 || o < best) {
			best = o
		}
	}
	return best, best >= 0
}
