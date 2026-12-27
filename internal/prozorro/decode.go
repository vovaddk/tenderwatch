package prozorro

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/vovaddk/tenderwatch/internal/safe"
	"github.com/vovaddk/tenderwatch/internal/tender"
)

// Limits keep one odd tender from filling the database or a page. Real tenders
// are far smaller; whatever is over the limit is cut, never refused.
const (
	maxTitle       = 1_000
	maxDescription = 20_000
	maxItems       = 2_000
	maxDocuments   = 2_000
	maxLots        = 500
	maxCancels     = 200
)

type apiMoney struct {
	Amount   json.Number `json:"amount"`
	Currency string      `json:"currency"`
	VAT      bool        `json:"valueAddedTaxIncluded"`
}

type apiAddress struct {
	Region string `json:"region"`
}

type apiPeriod struct {
	Start *time.Time `json:"startDate"`
	End   *time.Time `json:"endDate"`
}

type apiTender struct {
	ID              string    `json:"id"`
	TenderID        string    `json:"tenderID"`
	Title           string    `json:"title"`
	Description     string    `json:"description"`
	Status          string    `json:"status"`
	Method          string    `json:"procurementMethodType"`
	DateModified    time.Time `json:"dateModified"`
	Value           *apiMoney `json:"value"`
	EnquiryPeriod   apiPeriod `json:"enquiryPeriod"`
	TenderPeriod    apiPeriod `json:"tenderPeriod"`
	AuctionPeriod   apiPeriod `json:"auctionPeriod"`
	ProcuringEntity struct {
		Name       string `json:"name"`
		Identifier struct {
			ID        string `json:"id"`
			LegalName string `json:"legalName"`
		} `json:"identifier"`
		Address apiAddress `json:"address"`
	} `json:"procuringEntity"`
	Items []struct {
		ID             string `json:"id"`
		Description    string `json:"description"`
		Classification struct {
			ID          string `json:"id"`
			Description string `json:"description"`
		} `json:"classification"`
		Quantity json.Number `json:"quantity"`
		Unit     struct {
			Name string `json:"name"`
		} `json:"unit"`
		DeliveryAddress apiAddress `json:"deliveryAddress"`
	} `json:"items"`
	Lots []struct {
		ID            string    `json:"id"`
		Title         string    `json:"title"`
		Status        string    `json:"status"`
		Value         *apiMoney `json:"value"`
		AuctionPeriod apiPeriod `json:"auctionPeriod"`
	} `json:"lots"`
	Documents []struct {
		ID           string    `json:"id"`
		Title        string    `json:"title"`
		URL          string    `json:"url"`
		Kind         string    `json:"documentType"`
		DateModified time.Time `json:"dateModified"`
	} `json:"documents"`
	Cancellations []struct {
		ID     string `json:"id"`
		Reason string `json:"reason"`
		Status string `json:"status"`
		Lot    string `json:"relatedLot"`
	} `json:"cancellations"`
}

// Decode turns an API answer ({"data": {...}}) into the service's own model.
// Fields that are not listed in apiTender, contact people among them, are dropped.
func Decode(body []byte) (*tender.Tender, error) {
	var env struct {
		Data *apiTender `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("decode tender: %w", err)
	}
	a := env.Data
	if a == nil || a.ID == "" || a.Status == "" || utc(&a.DateModified) == nil {
		return nil, fmt.Errorf("decode tender: id, status or dateModified is missing")
	}
	t := &tender.Tender{
		ID: a.ID, Number: safe.Line(a.TenderID, 60), Title: safe.Line(a.Title, maxTitle),
		Description: cut(safe.Text(a.Description), maxDescription),
		Status:      a.Status, Method: a.Method, Value: money(a.Value),
		EnquiryEnd: utc(a.EnquiryPeriod.End), TenderStart: utc(a.TenderPeriod.Start), TenderEnd: utc(a.TenderPeriod.End),
		AuctionStart: utc(a.AuctionPeriod.Start), Modified: a.DateModified.UTC(),
		Buyer: tender.Buyer{
			Name:   safe.Line(first(a.ProcuringEntity.Identifier.LegalName, a.ProcuringEntity.Name), 500),
			Code:   safe.Line(a.ProcuringEntity.Identifier.ID, 20),
			Region: tender.Region(a.ProcuringEntity.Address.Region),
		},
	}
	for _, it := range a.Items[:min(len(a.Items), maxItems)] {
		t.Items = append(t.Items, tender.Item{
			ID: it.ID, Description: safe.Line(it.Description, 2_000),
			CPV: safe.Line(it.Classification.ID, 20), CPVName: safe.Line(it.Classification.Description, 300),
			Quantity: safe.Line(it.Quantity.String(), 40), Unit: safe.Line(it.Unit.Name, 60),
			Region: tender.Region(it.DeliveryAddress.Region),
		})
	}
	for _, l := range a.Lots[:min(len(a.Lots), maxLots)] {
		t.Lots = append(t.Lots, tender.Lot{ID: l.ID, Title: safe.Line(l.Title, maxTitle), Status: l.Status, Value: money(l.Value), AuctionStart: utc(l.AuctionPeriod.Start)})
		// With lots, the auction time lives on each lot. The earliest one matters.
		if s := utc(l.AuctionPeriod.Start); s != nil && l.Status != "cancelled" && (t.AuctionStart == nil || s.Before(*t.AuctionStart)) {
			t.AuctionStart = s
		}
	}
	// A replaced file keeps its id and appears once per version: keep the newest.
	index := map[string]int{}
	for _, d := range a.Documents[:min(len(a.Documents), maxDocuments)] {
		doc := tender.Document{ID: d.ID, Title: safe.Line(d.Title, 300), URL: safe.DocumentURL(d.URL), Kind: d.Kind}
		if m := utc(&d.DateModified); m != nil {
			doc.Modified = *m
		}
		if i, ok := index[d.ID]; ok {
			if !doc.Modified.Before(t.Documents[i].Modified) {
				t.Documents[i] = doc
			}
			continue
		}
		index[d.ID] = len(t.Documents)
		t.Documents = append(t.Documents, doc)
	}
	for _, c := range a.Cancellations[:min(len(a.Cancellations), maxCancels)] {
		t.Cancellations = append(t.Cancellations, tender.Cancellation{ID: c.ID, Reason: safe.Line(c.Reason, 1_000), Status: c.Status, LotID: c.Lot})
	}
	return t, nil
}

func money(m *apiMoney) *tender.Money {
	if m == nil {
		return nil
	}
	f, err := strconv.ParseFloat(m.Amount.String(), 64)
	// Above 9e13 hryvnias hundredths would no longer be exact in a float.
	if err != nil || f < 0 || f > 9e13 {
		return nil
	}
	return &tender.Money{Cents: int64(math.Round(f * 100)), Currency: safe.Line(m.Currency, 10), VAT: m.VAT}
}

// utc treats a date nobody could mean as absent: a year of 0 or 10000 cannot be
// stored and would break every page that sorts by date.
func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	if u.Year() < 2000 || u.Year() > 2100 {
		return nil
	}
	return &u
}

func first(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func cut(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit]) + "…"
}
