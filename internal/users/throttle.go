package users

import (
	"net/netip"
	"sync"
	"time"
)

const (
	loginTries   = 5  // for one login from one address
	addressTries = 30 // for one address, whatever the login
	window       = time.Minute
	maxTracked   = 10_000
)

// throttle allows a number of attempts per key within a minute. It lives in
// memory: a restart forgives everybody, which is harmless.
type throttle struct {
	mu    sync.Mutex
	seen  map[string]tries
	swept time.Time
}

type tries struct {
	n     int
	since time.Time
}

// allow counts an attempt before it is made, so that parallel guesses cannot
// all slip through while the first one is still being checked.
func (t *throttle) allow(key string, limit int, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.seen == nil {
		t.seen = map[string]tries{}
	}
	if now.Sub(t.swept) >= window {
		t.swept = now
		for k, v := range t.seen {
			if now.Sub(v.since) >= window {
				delete(t.seen, k)
			}
		}
	}
	x, known := t.seen[key]
	if now.Sub(x.since) >= window {
		x = tries{since: now}
	}
	if x.n >= limit {
		return false
	}
	if !known && len(t.seen) >= maxTracked {
		// Refusing newcomers would let a flood lock everybody out. Forgetting
		// somebody only gives them a few more tries.
		for k := range t.seen {
			delete(t.seen, k)
			break
		}
	}
	x.n++
	t.seen[key] = x
	return true
}

func (t *throttle) forget(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.seen, key)
}

// network is what one visitor cannot change at will: an IPv4 address, or the
// first half of an IPv6 one.
func network(address string) string {
	a, err := netip.ParseAddr(address)
	if err != nil { // some proxies add the port
		p, err := netip.ParseAddrPort(address)
		if err != nil {
			return "unknown"
		}
		a = p.Addr()
	}
	a = a.Unmap().WithZone("")
	if a.Is4() {
		return a.String()
	}
	p, _ := a.Prefix(64)
	return p.String()
}
