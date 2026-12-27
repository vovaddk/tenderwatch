package users

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vovaddk/tenderwatch/internal/testdb"
)

func TestAccounts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := &Service{DB: testdb.New(t), Now: time.Now}
	if _, err := s.Create(ctx, "olena", "Олена", "long enough", "uk"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		login, name, password string
		want                  error
	}{
		{"olena", "x", "long enough", ErrTaken}, {"Olena", "x", "long enough", ErrLogin}, {"a", "x", "long enough", ErrLogin}, {"taras", " ", "long enough", ErrName}, {"taras", "x", "коротко", ErrPassword},
	} {
		if _, err := s.Create(ctx, c.login, c.name, c.password, "uk"); !errors.Is(err, c.want) {
			t.Errorf("%+v: %v", c, err)
		}
	}
	token, err := s.Login(ctx, "olena", "long enough", "1.1.1.1")
	if err != nil {
		t.Fatal(err)
	}
	var hash string
	var stored []byte
	if err := s.DB.QueryRow(ctx, `SELECT pass_hash, token_hash FROM users, sessions`).Scan(&hash, &stored); err != nil {
		t.Fatal(err)
	}
	if hash == "long enough" || string(stored) == token || !same(t, "long enough", hash) || same(t, "long enougH", hash) {
		t.Error("secrets are kept or compared wrongly")
	}
	calendar, err := s.NewCalendar(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ResetPassword(ctx, "olena", "another secret"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ByCalendar(ctx, calendar); !errors.Is(err, ErrDenied) {
		t.Errorf("the calendar address survived a reset: %v", err)
	}
	if _, err := s.BySession(ctx, token); !errors.Is(err, ErrDenied) {
		t.Errorf("the session survived a reset: %v", err)
	}
	if err := s.ResetPassword(ctx, "nobody", "another secret"); err == nil {
		t.Error("an unknown login was accepted")
	}
	if token, err = s.Login(ctx, "olena", "another secret", "1.1.1.1"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "olena"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BySession(ctx, token); !errors.Is(err, ErrDenied) {
		t.Errorf("a deleted person is still signed in: %v", err)
	}
	if err := s.Delete(ctx, "olena"); err == nil {
		t.Error("deleted twice")
	}
}

// A password is reset while somebody signs in, or changes it, with the old one.
// The reset is caught before its commit, so the old hash has already been read.
func TestOldPasswordLosesToAReset(t *testing.T) {
	t.Parallel()
	for name, act := range map[string]func(context.Context, *Service, int64) error{
		"sign in": func(ctx context.Context, s *Service, _ int64) error {
			_, err := s.Login(ctx, "olena", "long enough", "1.1.1.1")
			return err
		},
		"change": func(ctx context.Context, s *Service, id int64) error {
			return s.ChangePassword(ctx, id, "long enough", "chosen by a thief", "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			s := &Service{DB: testdb.New(t), Now: time.Now}
			id, err := s.Create(ctx, "olena", "Олена", "long enough", "uk")
			if err != nil {
				t.Fatal(err)
			}
			fresh, err := hashPassword(ctx, "another secret")
			if err != nil {
				t.Fatal(err)
			}
			reset, err := s.DB.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = reset.Rollback(context.Background()) }()
			if _, err := reset.Exec(ctx, `UPDATE users SET pass_hash = $2 WHERE id = $1`, id, fresh); err != nil {
				t.Fatal(err)
			}
			result := make(chan error, 1)
			go func() { result <- act(ctx, s, id) }()
			for waits := false; !waits; time.Sleep(10 * time.Millisecond) {
				select {
				case err := <-result:
					t.Fatalf("did not wait for the reset: %v", err)
				default:
				}
				if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waits); err != nil {
					t.Fatal(err)
				}
			}
			if err := reset.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-result; !errors.Is(err, ErrDenied) {
				t.Errorf("the old password still worked: %v", err)
			}
			var sessions int
			var stored string
			if err := s.DB.QueryRow(ctx, `SELECT (SELECT count(*) FROM sessions), pass_hash FROM users`).Scan(&sessions, &stored); err != nil {
				t.Fatal(err)
			}
			if sessions != 0 || stored != fresh {
				t.Errorf("%d sessions, the reset password is kept: %v", sessions, stored == fresh)
			}
		})
	}
}

func TestDamagedHash(t *testing.T) {
	for _, stored := range []string{"", "damaged", "argon2id.*.*"} {
		if ok, err := checkPassword(context.Background(), "x", stored); ok || err == nil {
			t.Errorf("%q: %v %v", stored, ok, err)
		}
	}
}

func same(t *testing.T, password, stored string) bool {
	t.Helper()
	ok, err := checkPassword(context.Background(), password, stored)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// A flood of invented logins must neither fill the memory nor lock others out.
func TestLoginFlood(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := &Service{DB: testdb.New(t), Now: time.Now}
	if _, err := s.Create(ctx, "olena", "Олена", "long enough", "uk"); err != nil {
		t.Fatal(err)
	}
	for _, login := range []string{strings.Repeat("a", 100_000), "a\x00b", "", "о"} {
		if _, err := s.Login(ctx, login, "x", "1.1.1.1"); !errors.Is(err, ErrDenied) {
			t.Errorf("%.10q: %v", login, err)
		}
	}
	if len(s.throttle.seen) != 0 {
		t.Error("impossible logins take up memory")
	}
	now := time.Now()
	for i := range maxTracked {
		s.throttle.allow(fmt.Sprint("flood", i), loginTries, now)
	}
	if _, err := s.Login(ctx, "olena", "long enough", "2.2.2.2"); err != nil {
		t.Errorf("a flood locks out others: %v", err)
	}
	// One address, however many logins it tries and however long its IPv6 tail is.
	for i := range addressTries {
		s.throttle.allow(network(fmt.Sprintf("2001:db8::%x", i+1)), addressTries, now)
	}
	if _, err := s.Login(ctx, "olena", "long enough", "2001:db8::ffff"); !errors.Is(err, ErrWait) {
		t.Errorf("one network has endless tries: %v", err)
	}
}

func TestHashingQueue(t *testing.T) {
	hashing <- struct{}{}
	hashing <- struct{}{}
	defer func() { <-hashing; <-hashing }()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for range maxWaiting {
		wg.Go(func() { _, _ = derive(ctx, "x", make([]byte, saltSize)) })
	}
	for waiting.Load() < maxWaiting {
		time.Sleep(time.Millisecond)
	}
	if _, err := derive(ctx, "x", nil); !errors.Is(err, ErrWait) {
		t.Errorf("the queue is endless: %v", err)
	}
	cancel() // the senders hang up
	wg.Wait()
	if waiting.Load() != 0 {
		t.Errorf("%d still wait", waiting.Load())
	}
}

// Guesses sent all at once must be counted like guesses sent in a row.
func TestThrottleCountsParallelTries(t *testing.T) {
	var th throttle
	now := time.Now()
	var passed atomic.Int32
	var wg sync.WaitGroup
	for range 200 {
		wg.Go(func() {
			if th.allow("k", loginTries, now) {
				passed.Add(1)
			}
		})
	}
	wg.Wait()
	if passed.Load() != loginTries {
		t.Errorf("%d tries passed", passed.Load())
	}
	if !th.allow("k", loginTries, now.Add(window)) || !th.allow("other", loginTries, now) {
		t.Error("the pause does not end or hits others")
	}
	for i := range maxTracked + 50 {
		th.allow(string(rune(i+1000)), loginTries, now)
	}
	if len(th.seen) > maxTracked {
		t.Errorf("%d keys are kept", len(th.seen))
	}
}

func TestNetwork(t *testing.T) {
	for in, want := range map[string]string{
		"203.0.113.7": "203.0.113.7", "203.0.113.7:4711": "203.0.113.7", "::ffff:203.0.113.7": "203.0.113.7",
		"2001:db8:1:2:3::4": "2001:db8:1:2::/64", "[2001:db8:1:2:3::4]:4711": "2001:db8:1:2::/64", "me": "unknown", "": "unknown",
	} {
		if got := network(in); got != want {
			t.Errorf("network(%q) = %q, want %q", in, got, want)
		}
	}
}
