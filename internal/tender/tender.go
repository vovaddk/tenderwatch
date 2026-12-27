// Package tender holds the service's own view of a tender: only the fields it
// searches, compares and shows. Contact people are never copied into it.
package tender

import (
	"slices"
	"strings"
	"time"
)

type Tender struct {
	ID            string         `json:"id"`     // 32 hex characters, used by the API
	Number        string         `json:"number"` // UA-2026-12-24-000001-a, used by people
	Title         string         `json:"title"`
	Description   string         `json:"description,omitempty"`
	Status        string         `json:"status"`
	Method        string         `json:"method"`
	Buyer         Buyer          `json:"buyer"`
	Value         *Money         `json:"value,omitempty"`
	EnquiryEnd    *time.Time     `json:"enquiryEnd,omitempty"`
	TenderStart   *time.Time     `json:"tenderStart,omitempty"`
	TenderEnd     *time.Time     `json:"tenderEnd,omitempty"`
	AuctionStart  *time.Time     `json:"auctionStart,omitempty"`
	Items         []Item         `json:"items,omitempty"`
	Lots          []Lot          `json:"lots,omitempty"`
	Documents     []Document     `json:"documents,omitempty"`
	Cancellations []Cancellation `json:"cancellations,omitempty"`
	Modified      time.Time      `json:"modified"`
}

type Buyer struct {
	Name   string `json:"name"`
	Code   string `json:"code"` // EDRPOU
	Region string `json:"region,omitempty"`
}

// Money keeps the amount in hundredths, so equal sums always compare equal.
type Money struct {
	Cents    int64  `json:"cents"`
	Currency string `json:"currency"`
	VAT      bool   `json:"vat"`
}

type Item struct {
	ID          string `json:"id"`
	Description string `json:"description"`
	CPV         string `json:"cpv,omitempty"`
	CPVName     string `json:"cpvName,omitempty"`
	Quantity    string `json:"quantity,omitempty"`
	Unit        string `json:"unit,omitempty"`
	Region      string `json:"region,omitempty"`
}

type Lot struct {
	ID           string     `json:"id"`
	Title        string     `json:"title"`
	Status       string     `json:"status"`
	Value        *Money     `json:"value,omitempty"`
	AuctionStart *time.Time `json:"auctionStart,omitempty"`
}

type Document struct {
	ID       string    `json:"id"`
	Title    string    `json:"title"`
	URL      string    `json:"url"`
	Kind     string    `json:"kind,omitempty"`
	Modified time.Time `json:"modified"`
}

type Cancellation struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
	Status string `json:"status"`
	LotID  string `json:"lotId,omitempty"`
}

// OpenStatus reports whether offers can still be prepared or submitted.
func OpenStatus(status string) bool {
	return status == "active.enquiries" || status == "active.tendering"
}

// Methods lists the procedures a company can answer. Prozorro also publishes
// reports about contracts already signed and direct negotiations: there is
// nothing to bid on, so they are not collected.
var Methods = []string{
	"aboveThreshold", "aboveThresholdUA", "aboveThresholdEU", "openTendering",
	"aboveThresholdUA.defense", "simple.defense", "belowThreshold", "priceQuotation",
	"requestForProposal", "competitiveOrdering", "competitiveDialogueUA", "competitiveDialogueEU",
	"closeFrameworkAgreementUA", "esco",
}

func CompetitiveMethod(method string) bool { return slices.Contains(Methods, method) }

// OpenAt reports whether an offer can still be submitted at the given moment.
func (t *Tender) OpenAt(now time.Time) bool {
	return OpenStatus(t.Status) && (t.TenderEnd == nil || t.TenderEnd.After(now))
}

// Regions returns the distinct places of delivery. When no item names one, the
// buyer's own region is the best available answer.
func (t *Tender) Regions() []string {
	var out []string
	for _, it := range t.Items {
		if it.Region != "" && !slices.Contains(out, it.Region) {
			out = append(out, it.Region)
		}
	}
	if len(out) == 0 && t.Buyer.Region != "" {
		out = append(out, t.Buyer.Region)
	}
	return out
}

// CPVs returns the distinct ДК 021 codes without the check digit.
func (t *Tender) CPVs() []string {
	var out []string
	for _, it := range t.Items {
		code, _, _ := strings.Cut(it.CPV, "-")
		if code != "" && !slices.Contains(out, code) {
			out = append(out, code)
		}
	}
	return out
}
