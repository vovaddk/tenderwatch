package prozorro

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/vovaddk/tenderwatch/internal/tender"
)

const fixtures = "../../testdata/prozorro"

// Real answers of the API, saved in December 2026.
func TestDecodeRealAnswers(t *testing.T) {
	names, _ := filepath.Glob(filepath.Join(fixtures, "[0-9a-f]*.json"))
	names = slicesWithout(names, "feed.json")
	if len(names) < 10 {
		t.Fatalf("only %d saved answers", len(names))
	}
	withLots, withCancellation, versions := 0, 0, 0
	noValue, noRegion, foreign := 0, 0, 0 // all three really happen
	for _, name := range names {
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		d, err := Decode(raw)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if !validID(d.ID) || !strings.HasPrefix(d.Number, "UA-") || d.Title == "" || d.Buyer.Name == "" || d.Buyer.Code == "" || d.Modified.IsZero() || d.TenderEnd == nil || len(d.Items) == 0 {
			t.Errorf("%s: something is missing: %+v", name, d)
		}
		if d.Value == nil {
			noValue++
		} else if d.Value.Cents <= 0 || d.Value.Currency == "" {
			t.Errorf("%s: value %+v", name, d.Value)
		}
		if !tender.CompetitiveMethod(d.Method) {
			foreign++
		}
		for _, i := range d.Items {
			if len(i.CPV) != 10 || i.Description == "" {
				t.Errorf("%s: item %+v", name, i)
			}
		}
		if len(d.Regions()) == 0 {
			noRegion++
		}
		seen := map[string]bool{}
		for _, x := range d.Documents {
			if seen[x.ID] {
				t.Errorf("%s: document %s twice", name, x.ID)
			}
			seen[x.ID] = true
			if x.URL == "" {
				t.Errorf("%s: a real document link was refused", name)
			}
		}
		var api struct{ Data apiTender }
		if err := json.Unmarshal(raw, &api); err != nil {
			t.Fatal(err)
		}
		if len(api.Data.Documents) > len(d.Documents) {
			versions++
		}
		if len(d.Lots) > 0 {
			withLots++
		}
		if len(d.Cancellations) > 0 {
			withCancellation++
		}
	}
	if withLots == 0 || versions == 0 {
		t.Errorf("the saved answers no longer cover lots (%d) or replaced documents (%d)", withLots, versions)
	}
	if noValue != 1 || noRegion != 1 || foreign != 1 {
		t.Errorf("without a value %d, without a region %d, of other procedures %d; want one of each", noValue, noRegion, foreign)
	}
	t.Logf("lots in %d, cancellations in %d, replaced documents in %d of %d", withLots, withCancellation, versions, len(names))
}

func slicesWithout(list []string, name string) []string {
	var out []string
	for _, s := range list {
		if filepath.Base(s) != name {
			out = append(out, s)
		}
	}
	return out
}

// The saved answers are published with the code, so nobody's contacts may be in them.
func TestSavedDataHasNoContacts(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join(fixtures, "*.json"))
	files = append(files, "../../eval/tenders.jsonl")
	contacts := regexp.MustCompile(`(?i)[\w.+-]+@[\w-]+\.\w{2,}|\+?38[ (-]*0\d{2}[ )-]*\d{3}|"contactPoints?"|"telephone"|"signerInfo"`)
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if m := contacts.Find(raw); m != nil {
			t.Errorf("%s contains %q", f, m)
		}
	}
}

func TestDecodeRefusesAndCuts(t *testing.T) {
	for _, bad := range []string{``, `{}`, `{"data":null}`, `{"data":{"id":"x"}}`, `{"data":{"id":"x","status":"complete","dateModified":"yesterday"}}`, `[1]`} {
		if _, err := Decode([]byte(bad)); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
	ok := `{"data":{"id":"x","status":"active.tendering","dateModified":"2026-12-24T12:00:00+02:00","title":"` + strings.Repeat("ї", 5000) + `",
		"value":{"amount":1234.565,"currency":"UAH"},"documents":[{"id":"1","title":"a","url":"http://evil.example/"}]}}`
	d, err := Decode([]byte(ok))
	if err != nil {
		t.Fatal(err)
	}
	if n := len([]rune(d.Title)); n != maxTitle {
		t.Errorf("title of %d characters", n)
	}
	if d.Documents[0].URL != "" {
		t.Error("a link to another site was kept")
	}
	for amount, cents := range map[string]int64{"0.1": 10, "1730649.6": 173064960, "99999999999.99": 9999999999999} {
		if m := money(&apiMoney{Amount: json.Number(amount)}); m == nil || m.Cents != cents {
			t.Errorf("%s: %+v", amount, m)
		}
	}
	for _, amount := range []string{"-1", "1e30", "", "x"} {
		if m := money(&apiMoney{Amount: json.Number(amount)}); m != nil {
			t.Errorf("%s: %+v", amount, m)
		}
	}
}

func TestRealFeedPage(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(fixtures, "feed.json"))
	if err != nil {
		t.Fatal(err)
	}
	var agent, query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agent, query = r.UserAgent(), r.URL.RawQuery
		_, _ = w.Write(raw)
	}))
	defer srv.Close()
	c := New(Options{BaseURL: srv.URL, Interval: time.Microsecond})
	p, err := c.Feed(context.Background(), "1766570400", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Items) != bytes.Count(raw, []byte(`"dateModified"`)) || p.Next == "" || p.Next == "1766570400" {
		t.Errorf("%d items, next %q", len(p.Items), p.Next)
	}
	if !strings.Contains(query, "offset=1766570400") || strings.Contains(query, "procuringEntity") {
		t.Errorf("asked for %s", query)
	}
	if !strings.Contains(agent, "unofficial") || strings.ContainsAny(agent, "@\\") {
		t.Errorf("agent %q", agent)
	}
}

func TestRequestsKeepTheirDistance(t *testing.T) {
	var times []time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		times = append(times, time.Now())
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	const gap = 60 * time.Millisecond
	c := New(Options{BaseURL: srv.URL, Interval: gap})
	start := time.Now()
	done := make(chan struct{})
	for range 6 {
		go func() {
			_, _ = c.Tender(context.Background(), strings.Repeat("a", 32))
			done <- struct{}{}
		}()
	}
	for range 6 {
		<-done
	}
	if spent := time.Since(start); spent < 5*gap || len(times) != 6 {
		t.Errorf("%d requests in %v", len(times), spent)
	}
}

func TestImpossibleDatesAreAbsent(t *testing.T) {
	for _, date := range []string{"0000-06-01T10:00:00Z", "9999-12-31T23:59:59-05:00"} {
		body := `{"data": {"id": "a", "status": "active.tendering", "dateModified": "2026-12-21T10:00:00Z", "auctionPeriod": {"startDate": "` + date + `"},
			"documents": [{"id": "d", "dateModified": "` + date + `"}],
			"lots": [{"id": "l1", "status": "cancelled", "auctionPeriod": {"startDate": "2026-12-22T10:00:00Z"}}, {"id": "l2", "status": "active", "auctionPeriod": {"startDate": "2026-12-23T10:00:00Z"}}]}}`
		x, err := Decode([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		if x.AuctionStart == nil || x.AuctionStart.Day() != 23 {
			t.Errorf("auction %v, want the one of the live lot", x.AuctionStart)
		}
		if _, err := json.Marshal(x); err != nil {
			t.Error(err)
		}
		if _, err := Decode([]byte(`{"data": {"id": "a", "status": "x", "dateModified": "` + date + `"}}`)); err == nil {
			t.Error("a tender without a usable date was accepted")
		}
	}
}
