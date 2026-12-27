// Package prozorro talks to the public Prozorro API: reads the change feed and
// single tenders, slowly and politely.
package prozorro

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vovaddk/tenderwatch/internal/tender"
)

const (
	DefaultBaseURL = "https://public-api.prozorro.gov.ua/api/2.5"
	userAgent      = "tenderwatch/1 (tender alerts; unofficial client)"
	maxBody        = 64 << 20
)

// ErrNotFound means the server answered that the tender does not exist.
var ErrNotFound = errors.New("not found")

// ErrBadOffset means the server refused a saved feed position.
var ErrBadOffset = errors.New("feed position refused")

// Options tune the client. Zero values give the polite defaults.
type Options struct {
	BaseURL  string
	Interval time.Duration // shortest pause between two requests
	Timeout  time.Duration // for one attempt, body included
	Attempts int
	Backoff  time.Duration // first retry pause; it doubles every time
}

type Client struct {
	opt  Options
	http *http.Client

	mu      sync.Mutex
	next    time.Time // earliest moment for the next request
	session string    // SESSION cookie, see remember
}

func New(opt Options) *Client {
	if opt.BaseURL == "" {
		opt.BaseURL = DefaultBaseURL
	}
	opt.BaseURL = strings.TrimRight(opt.BaseURL, "/")
	if opt.Interval == 0 {
		opt.Interval = 500 * time.Millisecond
	}
	if opt.Timeout == 0 {
		opt.Timeout = 30 * time.Second
	}
	if opt.Attempts == 0 {
		opt.Attempts = 5
	}
	if opt.Backoff == 0 {
		opt.Backoff = 2 * time.Second
	}
	return &Client{opt: opt, http: &http.Client{
		// A redirect could lead anywhere; the API does not need one.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// FeedItem is one line of the change feed.
type FeedItem struct {
	ID       string
	Status   string
	Method   string
	Modified time.Time
}

type Page struct {
	Items []FeedItem
	Next  string // position to continue from; opaque
}

// OffsetAt builds a starting position for the very first run. Later positions
// must come from Page.Next: the server encodes ties in them.
func OffsetAt(t time.Time) string { return strconv.FormatInt(t.Unix(), 10) }

// Feed reads one page of changes, oldest first.
func (c *Client) Feed(ctx context.Context, offset string, limit int) (Page, error) {
	q := url.Values{"limit": {strconv.Itoa(limit)}, "opt_fields": {"status,procurementMethodType"}, "offset": {offset}}
	body, err := c.get(ctx, "/tenders?"+q.Encode())
	if err != nil {
		var se *StatusError
		if errors.Is(err, ErrNotFound) || errors.As(err, &se) && (se.Code == 400 || se.Code == 422) {
			return Page{}, fmt.Errorf("%w: %w", ErrBadOffset, err)
		}
		return Page{}, err
	}
	var env struct {
		Data []struct {
			ID           string    `json:"id"`
			Status       string    `json:"status"`
			Method       string    `json:"procurementMethodType"`
			DateModified time.Time `json:"dateModified"`
		} `json:"data"`
		NextPage struct {
			Offset any `json:"offset"`
		} `json:"next_page"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return Page{}, fmt.Errorf("decode feed page: %w", err)
	}
	p := Page{Next: offset}
	switch o := env.NextPage.Offset.(type) {
	case string:
		p.Next = o
	case float64:
		p.Next = strconv.FormatFloat(o, 'f', -1, 64)
	}
	if len(env.Data) > 0 && (p.Next == offset || p.Next == "") {
		// Advancing is impossible and stopping silently would hide it.
		return Page{}, fmt.Errorf("feed page has %d changes but no new position", len(env.Data))
	}
	for _, d := range env.Data {
		if !validID(d.ID) {
			return Page{}, fmt.Errorf("feed page has a malformed tender id %q", d.ID)
		}
		p.Items = append(p.Items, FeedItem{ID: d.ID, Status: d.Status, Method: d.Method, Modified: d.DateModified.UTC()})
	}
	return p, nil
}

// Tender reads one tender.
func (c *Client) Tender(ctx context.Context, id string) (*tender.Tender, error) {
	if !validID(id) {
		return nil, fmt.Errorf("malformed tender id %q", id)
	}
	body, err := c.get(ctx, "/tenders/"+id)
	if err != nil {
		return nil, err
	}
	t, err := Decode(body)
	if err != nil {
		return nil, err
	}
	if t.ID != id {
		return nil, fmt.Errorf("asked for tender %s, got %s", id, t.ID)
	}
	return t, nil
}

func validID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, r := range id {
		if !strings.ContainsRune("0123456789abcdef", r) {
			return false
		}
	}
	return true
}

// StatusError is an answer other than 200.
type StatusError struct {
	Code       int
	RetryAfter time.Duration
}

func (e *StatusError) Error() string { return fmt.Sprintf("server answered %d", e.Code) }

func (e *StatusError) temporary() bool {
	return e.Code == http.StatusTooManyRequests || e.Code == http.StatusRequestTimeout ||
		e.Code == http.StatusPreconditionFailed || e.Code >= 500
}

// get repeats temporary failures. Reading is safe to repeat, so a broken
// connection or a half-received body simply means one more attempt.
func (c *Client) get(ctx context.Context, path string) ([]byte, error) {
	var last error
	for attempt := range c.opt.Attempts {
		if attempt > 0 {
			pause := c.opt.Backoff << (attempt - 1)
			pause += rand.N(pause/2 + 1) //nolint:gosec // spreads retries, protects nothing
			var se *StatusError
			if errors.As(last, &se) && se.RetryAfter > pause {
				pause = se.RetryAfter
			}
			c.holdFor(pause) // everyone waits, not only this request
		}
		if err := c.wait(ctx); err != nil {
			return nil, err
		}
		body, err := c.once(ctx, path)
		if err == nil {
			return body, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var se *StatusError
		if errors.As(err, &se) && !se.temporary() {
			if se.Code == http.StatusNotFound || se.Code == http.StatusGone {
				return nil, ErrNotFound
			}
			return nil, err
		}
		last = err
	}
	return nil, fmt.Errorf("gave up after %d attempts: %w", c.opt.Attempts, last)
}

func (c *Client) once(ctx context.Context, path string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, c.opt.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.opt.BaseURL+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	c.mu.Lock()
	if c.session != "" {
		req.AddCookie(&http.Cookie{Name: "SESSION", Value: c.session}) //nolint:gosec // the flags matter only when a server sets a cookie
	}
	c.mu.Unlock()
	res, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	c.remember(res)
	if res.StatusCode != http.StatusOK {
		_, _ = io.CopyN(io.Discard, res.Body, 4<<10) // lets the connection be reused
		return nil, &StatusError{Code: res.StatusCode, RetryAfter: retryAfter(res.Header.Get("Retry-After"))}
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	if len(body) > maxBody {
		return nil, fmt.Errorf("answer is larger than %d MB", maxBody>>20)
	}
	return body, nil
}

// remember keeps the SESSION cookie. The API runs on several database replicas;
// this cookie asks for answers no older than the ones already seen.
func (c *Client) remember(res *http.Response) {
	for _, ck := range res.Cookies() {
		if ck.Name == "SESSION" && len(ck.Value) < 4096 {
			c.mu.Lock()
			c.session = ck.Value
			c.mu.Unlock()
		}
	}
}

func (c *Client) holdFor(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if until := time.Now().Add(d); until.After(c.next) {
		c.next = until
	}
}

// wait hands out request slots at least Interval apart, across all callers.
func (c *Client) wait(ctx context.Context) error {
	c.mu.Lock()
	now := time.Now()
	slot := c.next
	if slot.Before(now) {
		slot = now
	}
	c.next = slot.Add(c.opt.Interval)
	c.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Until(slot)):
		return nil
	}
}

const maxRetryAfter = 10 * time.Minute

func retryAfter(v string) time.Duration {
	if s, err := strconv.Atoi(v); err == nil && s > 0 {
		return min(time.Duration(s)*time.Second, maxRetryAfter)
	}
	if t, err := http.ParseTime(v); err == nil {
		return min(max(time.Until(t), 0), maxRetryAfter)
	}
	return 0
}
