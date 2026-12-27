// Package diff compares two versions of a tender and names what changed.
package diff

import (
	"slices"
	"time"

	"github.com/vovaddk/tenderwatch/internal/tender"
)

// Kinds of change. The texts for people live in the i18n package.
const (
	Status        = "status"
	Cancelled     = "cancelled"
	Cancelling    = "cancelling"
	CancelOff     = "cancel_off"
	LotCancelled  = "lot_cancelled"
	DeadlineLater = "deadline_later"
	DeadlineSoon  = "deadline_sooner"
	EnquiryEnd    = "enquiry_end"
	Auction       = "auction"
	LotAuction    = "lot_auction"
	Value         = "value"
	LotValue      = "lot_value"
	Title         = "title"
	Description   = "description"
	DocAdded      = "doc_added"
	DocReplaced   = "doc_replaced"
	DocRemoved    = "doc_removed"
	ItemAdded     = "item_added"
	ItemRemoved   = "item_removed"
	ItemChanged   = "item_changed"
	ItemAmount    = "item_amount"
	ItemPlace     = "item_place"
	ItemCode      = "item_code"
	LotAdded      = "lot_added"
	LotRemoved    = "lot_removed"
)

// Change is one difference. Old and New hold plain values: a status code, a
// text, an RFC 3339 time or, for money, hundredths with a currency.
type Change struct {
	Kind      string        `json:"kind"`
	Important bool          `json:"important"`
	Subject   string        `json:"subject,omitempty"` // the document, item or lot
	Old       string        `json:"old,omitempty"`
	New       string        `json:"new,omitempty"`
	OldMoney  *tender.Money `json:"oldMoney,omitempty"`
	NewMoney  *tender.Money `json:"newMoney,omitempty"`
}

// Between lists the changes from old to now, important ones first.
//
// Important means "a person preparing an offer may have to act". While offers
// are accepted, that covers conditions and documents. Once they are not, only the
// outcome matters: the paperwork that follows is recorded as minor.
func Between(old, now *tender.Tender) []Change {
	var out []Change
	add := func(c Change) { out = append(out, c) }
	open := tender.OpenStatus(now.Status)

	if old.Status != now.Status {
		c := Change{Kind: Status, Old: old.Status, New: now.Status, Important: true}
		if now.Status == "cancelled" {
			c.Kind = Cancelled
			c.Subject = cancelReason(now, "")
		}
		// Moving from questions to offers is the planned course of events.
		if old.Status == "active.enquiries" && now.Status == "active.tendering" {
			c.Important = false
		}
		add(c)
	}
	cancellations := byID(old.Cancellations, func(c tender.Cancellation) string { return c.ID })
	for _, c := range now.Cancellations {
		if c.LotID != "" || now.Status == "cancelled" {
			continue
		}
		// A draft is not announced yet; "unsuccessful" and "invalid" mean that
		// the tender goes on.
		before := cancellations[c.ID].Status
		was, is := before == "pending" || before == "active", c.Status == "pending" || c.Status == "active"
		switch {
		case is && !was:
			add(Change{Kind: Cancelling, Subject: c.Reason, Old: before, New: c.Status, Important: true})
		case was && !is:
			add(Change{Kind: CancelOff, Old: before, New: c.Status, Important: true})
		}
	}

	if !same(old.TenderEnd, now.TenderEnd) {
		c := Change{Kind: DeadlineLater, Old: stamp(old.TenderEnd), New: stamp(now.TenderEnd), Important: open}
		if old.TenderEnd != nil && now.TenderEnd != nil && now.TenderEnd.Before(*old.TenderEnd) {
			c.Kind = DeadlineSoon
		}
		add(c)
	}
	if !same(old.EnquiryEnd, now.EnquiryEnd) {
		add(Change{Kind: EnquiryEnd, Old: stamp(old.EnquiryEnd), New: stamp(now.EnquiryEnd)})
	}
	// Several lots have an auction each, and those are compared below.
	perLot := len(now.Lots) > 1 && slices.ContainsFunc(now.Lots, func(l tender.Lot) bool { return l.AuctionStart != nil })
	if !same(old.AuctionStart, now.AuctionStart) && !perLot {
		// The first auction date appears by itself; a moved one needs attention.
		add(Change{Kind: Auction, Old: stamp(old.AuctionStart), New: stamp(now.AuctionStart), Important: old.AuctionStart != nil && now.AuctionStart != nil})
	}
	if !sameMoney(old.Value, now.Value) {
		add(Change{Kind: Value, OldMoney: old.Value, NewMoney: now.Value, Important: open})
	}

	lots := byID(old.Lots, func(l tender.Lot) string { return l.ID })
	for _, l := range now.Lots {
		before, ok := lots[l.ID]
		delete(lots, l.ID)
		switch {
		case !ok:
			add(Change{Kind: LotAdded, Subject: l.Title, Important: open})
			continue
		case before.Status != l.Status && l.Status == "cancelled" && now.Status != "cancelled":
			add(Change{Kind: LotCancelled, Subject: l.Title, New: cancelReason(now, l.ID), Important: true})
		}
		if !same(before.AuctionStart, l.AuctionStart) && len(now.Lots) > 1 && l.Status != "cancelled" {
			add(Change{Kind: LotAuction, Subject: l.Title, Old: stamp(before.AuctionStart), New: stamp(l.AuctionStart), Important: before.AuctionStart != nil && l.AuctionStart != nil})
		}
		// With a single lot its value repeats the tender's own.
		// A change of VAT alone is said once, about the whole tender.
		said := onlyVAT(before.Value, l.Value) && onlyVAT(old.Value, now.Value)
		if !sameMoney(before.Value, l.Value) && len(now.Lots) > 1 && !said {
			add(Change{Kind: LotValue, Subject: l.Title, OldMoney: before.Value, NewMoney: l.Value, Important: open})
		}
	}
	for _, l := range old.Lots {
		if _, gone := lots[l.ID]; gone {
			add(Change{Kind: LotRemoved, Subject: l.Title, Important: open})
		}
	}

	items := byID(old.Items, func(i tender.Item) string { return i.ID })
	for _, i := range now.Items {
		before, ok := items[i.ID]
		delete(items, i.ID)
		if !ok {
			add(Change{Kind: ItemAdded, Subject: i.Description, New: amount(i), Important: open})
			continue
		}
		for _, x := range []struct{ kind, old, now string }{
			{ItemChanged, before.Description, i.Description}, {ItemAmount, amount(before), amount(i)}, {ItemPlace, before.Region, i.Region}, {ItemCode, before.CPV, i.CPV},
		} {
			if x.old != x.now {
				add(Change{Kind: x.kind, Subject: i.Description, Old: x.old, New: x.now, Important: open})
			}
		}
	}
	for _, i := range old.Items {
		if _, gone := items[i.ID]; gone {
			add(Change{Kind: ItemRemoved, Subject: i.Description, Important: open})
		}
	}

	if old.Title != now.Title {
		add(Change{Kind: Title, Old: old.Title, New: now.Title})
	}
	if old.Description != now.Description {
		add(Change{Kind: Description, Old: old.Description, New: now.Description})
	}

	docs := byID(old.Documents, func(d tender.Document) string { return d.ID })
	for _, d := range now.Documents {
		before, ok := docs[d.ID]
		delete(docs, d.ID)
		// Signatures are attached to everything and say nothing new.
		important := open && !Signature(d.Title)
		if !ok {
			add(Change{Kind: DocAdded, Subject: d.Title, New: d.Kind, Important: important})
		} else if !before.Modified.Equal(d.Modified) || before.Title != d.Title {
			add(Change{Kind: DocReplaced, Subject: d.Title, Important: important})
		}
	}
	for _, d := range old.Documents {
		if _, gone := docs[d.ID]; gone {
			add(Change{Kind: DocRemoved, Subject: d.Title, Important: open && !Signature(d.Title)})
		}
	}

	slices.SortStableFunc(out, func(a, b Change) int {
		switch {
		case a.Important == b.Important:
			return 0
		case a.Important:
			return -1
		}
		return 1
	})
	return out
}

// Signature reports whether a document is only an electronic signature.
func Signature(title string) bool {
	return title == "sign.p7s" || len(title) > 4 && title[len(title)-4:] == ".p7s"
}

func cancelReason(t *tender.Tender, lot string) string {
	for _, c := range slices.Backward(t.Cancellations) {
		if c.LotID == lot && c.Reason != "" {
			return c.Reason
		}
	}
	return ""
}

func byID[T any](list []T, id func(T) string) map[string]T {
	m := make(map[string]T, len(list))
	for _, v := range list {
		m[id(v)] = v
	}
	return m
}

func amount(i tender.Item) string {
	if i.Quantity == "" {
		return ""
	}
	return i.Quantity + " " + i.Unit
}

func same(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// onlyVAT tells that the amount stayed and only its relation to VAT changed.
func onlyVAT(a, b *tender.Money) bool {
	return a != nil && b != nil && a.VAT != b.VAT && a.Cents == b.Cents && a.Currency == b.Currency
}

func sameMoney(a, b *tender.Money) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func stamp(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
