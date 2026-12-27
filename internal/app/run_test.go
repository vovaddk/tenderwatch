package app

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/vovaddk/tenderwatch/internal/fake"
	"github.com/vovaddk/tenderwatch/internal/testdb"
)

func TestRunAndStop(t *testing.T) {
	db := testdb.New(t)
	prozorro, telegram := httptest.NewServer(fake.NewProzorro()), httptest.NewServer(&fake.Telegram{})
	defer prozorro.Close()
	defer telegram.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := ln.Addr().String()
	c := Config{Listen: address, PublicURL: "http://" + address, Token: "1:x", Backfill: 24 * time.Hour, Keep: 24 * time.Hour,
		ProzorroURL: prozorro.URL + "/api/2.5", TelegramURL: telegram.URL, Interval: time.Millisecond, Poll: time.Minute}
	a, err := New(c, db, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Run(context.Background()); err == nil {
		t.Fatal("started on a busy port")
	}
	_ = ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	ready := false
	for range 100 {
		if res, err := http.Get(c.PublicURL + "/healthz"); err == nil {
			res.Body.Close()
			if ready = res.StatusCode == 200 && a.botName.Load() != nil; ready {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ready {
		t.Error("the service did not become ready")
	}
	// Everything is waiting now: the feed for a minute, the bot in a long request.
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
		t.Logf("stopped in %v", time.Since(start))
	case <-time.After(10 * time.Second):
		t.Fatal("the service does not stop")
	}
}
