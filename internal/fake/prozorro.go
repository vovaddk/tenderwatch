// Package fake imitates Prozorro and Telegram, failures included. Tests and the
// demo use it, so neither ever touches the real services.
package fake

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Fault spoils one answer.
type Fault int

const (
	None        Fault = iota
	TooMany           // 429 with Retry-After: 1
	ServerError       // 500
	CutBody           // half of the answer, then a closed connection
	Hang              // no answer until the client gives up
	Stale             // Prozorro only: the previous version of the tender
	Garbage           // 200 with something that is not JSON
	// Telegram only.
	AcceptThenCut // the message IS delivered, but the answer is lost
	Gateway       // 502 with an HTML page
	Forbidden     // the bot was blocked
	Unauthorized  // the token is wrong
	Migrated      // the group has a new id
	BadRequest    // the text cannot be parsed
)

// Prozorro serves tenders from memory the way the real API does: the feed is
// ordered by the moment of saving, and a position encodes ties.
type Prozorro struct {
	mu       sync.Mutex
	docs     map[string][]map[string]any // versions, oldest first
	modified map[string]float64          // moment of saving, seconds
	faults   []Fault
	Requests []string // paths in the order of arrival
	Agents   map[string]bool
}

func NewProzorro() *Prozorro {
	return &Prozorro{docs: map[string][]map[string]any{}, modified: map[string]float64{}, Agents: map[string]bool{}}
}

// Put saves a new version of a tender at the given moment.
func (p *Prozorro) Put(doc map[string]any, at time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	id := doc["id"].(string)
	doc = clone(doc)
	doc["dateModified"] = at.Format("2006-01-02T15:04:05.000000Z07:00")
	p.docs[id] = append(p.docs[id], doc)
	p.modified[id] = float64(at.UnixMilli()) / 1000
}

// Fail plans the faults of the next requests, one each.
func (p *Prozorro) Fail(f ...Fault) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.faults = append(p.faults, f...)
}

func clone(m map[string]any) map[string]any {
	b, _ := json.Marshal(m)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

func (p *Prozorro) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.Requests = append(p.Requests, r.URL.RequestURI())
	p.Agents[r.UserAgent()] = true
	fault := None
	if len(p.faults) > 0 {
		fault, p.faults = p.faults[0], p.faults[1:]
	}
	var body any
	status := http.StatusOK
	rest := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/api/2.5"), "/tenders")
	if rest == "" {
		status, body = p.feed(r)
	} else {
		v := p.docs[strings.TrimPrefix(rest, "/")]
		switch {
		case len(v) == 0:
			status, body = http.StatusNotFound, map[string]any{"status": "error"}
		case fault == Stale && len(v) > 1:
			body = map[string]any{"data": v[len(v)-2]}
		default:
			body = map[string]any{"data": v[len(v)-1]}
		}
	}
	p.mu.Unlock()

	http.SetCookie(w, &http.Cookie{Name: "SESSION", Value: "fake", Path: "/"})
	raw, _ := json.Marshal(body)
	if spoil(w, r, fault, raw) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func spoil(w http.ResponseWriter, r *http.Request, f Fault, raw []byte) bool {
	switch f {
	case TooMany:
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
	case ServerError:
		w.WriteHeader(http.StatusInternalServerError)
	case CutBody:
		w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
		_, _ = w.Write(raw[:len(raw)/2])
		panic(http.ErrAbortHandler)
	case Hang:
		<-r.Context().Done()
	case Garbage:
		_, _ = w.Write([]byte("<html>maintenance</html>"))
	default:
		return false
	}
	return true
}

func (p *Prozorro) feed(r *http.Request) (int, any) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 100
	}
	parts := strings.Split(r.URL.Query().Get("offset"), ".")
	var after float64
	var skip int
	var err error
	switch len(parts) {
	case 1:
		after, err = strconv.ParseFloat(parts[0], 64)
	case 4: // seconds.milliseconds.skip.hash
		after, err = strconv.ParseFloat(parts[0]+"."+parts[1], 64)
		skip, _ = strconv.Atoi(parts[2])
	default:
		err = fmt.Errorf("bad")
	}
	if err != nil {
		return http.StatusNotFound, map[string]any{"status": "error", "errors": []any{map[string]any{"name": "offset"}}}
	}
	type row struct {
		id string
		at float64
	}
	var rows []row
	for id, at := range p.modified {
		if at >= after {
			rows = append(rows, row{id, at})
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		return rows[i].at < rows[j].at || rows[i].at == rows[j].at && rows[i].id < rows[j].id
	})
	ties := 0
	for ties < len(rows) && ties < skip && rows[ties].at == after {
		ties++
	}
	rows = rows[ties:]
	rows = rows[:min(len(rows), limit)]
	data := []any{}
	next := r.URL.Query().Get("offset")
	var ids []string
	for _, x := range rows {
		v := p.docs[x.id]
		d := v[len(v)-1]
		data = append(data, map[string]any{"id": x.id, "dateModified": d["dateModified"], "status": d["status"], "procurementMethodType": d["procurementMethodType"]})
	}
	if len(rows) > 0 {
		last := rows[len(rows)-1].at
		n := 0
		for _, x := range rows {
			if x.at == last {
				n++
				ids = append(ids, x.id)
			}
		}
		if last == after {
			n += ties
		}
		h := md5.Sum([]byte(strings.Join(ids, "")))
		next = fmt.Sprintf("%.3f.%d.%s", last, n, hex.EncodeToString(h[:]))
	}
	return http.StatusOK, map[string]any{"data": data, "next_page": map[string]any{"offset": next}}
}
