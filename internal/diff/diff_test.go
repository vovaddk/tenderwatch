package diff

import (
	"slices"
	"testing"
	"time"

	"github.com/vovaddk/tenderwatch/internal/tender"
)

func base() *tender.Tender {
	end := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	return &tender.Tender{
		ID: "a", Title: "Папір", Status: "active.tendering", TenderEnd: &end,
		Value: &tender.Money{Cents: 100_00, Currency: "UAH"},
		Items: []tender.Item{{ID: "i1", Description: "Папір А4", Quantity: "10", Unit: "пачка"}},
		Lots:  []tender.Lot{{ID: "l1", Title: "Лот 1", Status: "active"}, {ID: "l2", Title: "Лот 2", Status: "active"}},
		Documents: []tender.Document{
			{ID: "d1", Title: "Документація.docx", Modified: end}, {ID: "d2", Title: "sign.p7s", Modified: end},
		},
	}
}

func kinds(list []Change, important bool) (out []string) {
	for _, c := range list {
		if c.Important == important {
			out = append(out, c.Kind)
		}
	}
	slices.Sort(out)
	return out
}

func TestBetween(t *testing.T) {
	day := func(d int) *time.Time { x := time.Date(2026, 12, d, 10, 0, 0, 0, time.UTC); return &x }
	cases := []struct {
		name             string
		edit             func(*tender.Tender)
		important, minor []string
	}{
		{"nothing", func(*tender.Tender) {}, nil, nil},
		{"extended", func(x *tender.Tender) { x.TenderEnd = day(31) }, []string{DeadlineLater}, nil},
		{"shortened", func(x *tender.Tender) { x.TenderEnd = day(28) }, []string{DeadlineSoon}, nil},
		{"value", func(x *tender.Tender) { x.Value = &tender.Money{Cents: 1, Currency: "UAH"} }, []string{Value}, nil},
		{"value hidden", func(x *tender.Tender) { x.Value = nil }, []string{Value}, nil},
		{"document", func(x *tender.Tender) {
			x.Documents[0].Modified = *day(29)
			x.Documents = append(x.Documents, tender.Document{ID: "d3", Title: "Зміни.docx"})
		}, []string{DocAdded, DocReplaced}, nil},
		{"document removed", func(x *tender.Tender) { x.Documents = x.Documents[1:] }, []string{DocRemoved}, nil},
		{"signature", func(x *tender.Tender) { x.Documents[1].Modified = *day(29) }, nil, []string{DocReplaced}},
		{"description", func(x *tender.Tender) { x.Description = "Інше"; x.Title = "Папір офісний" }, nil, []string{Description, Title}},
		{"cancelled", func(x *tender.Tender) {
			x.Status = "cancelled"
			x.Cancellations = []tender.Cancellation{{ID: "c", Status: "active", Reason: "Помилка"}}
		}, []string{Cancelled}, nil},
		{"cancellation announced", func(x *tender.Tender) {
			x.Cancellations = []tender.Cancellation{{ID: "c", Status: "pending", Reason: "Помилка"}}
		}, []string{Cancelling}, nil},
		{"cancellation drafted", func(x *tender.Tender) {
			x.Cancellations = []tender.Cancellation{{ID: "c", Status: "draft", Reason: "Помилка"}}
		}, nil, nil},
		{"quantity and description at once", func(x *tender.Tender) {
			x.Items[0].Quantity, x.Items[0].Description = "10000", "Папір офісний А4"
		}, []string{ItemAmount, ItemChanged}, nil},
		{"place and code", func(x *tender.Tender) {
			x.Items[0].Region, x.Items[0].CPV = "Львівська область", "30197630-1"
		}, []string{ItemCode, ItemPlace}, nil},
		{"auction of one lot", func(x *tender.Tender) { x.Lots[0].AuctionStart = day(30) }, nil, []string{LotAuction}},
		{"lot cancelled", func(x *tender.Tender) { x.Lots[1].Status = "cancelled" }, []string{LotCancelled}, nil},
		{"lots", func(x *tender.Tender) { x.Lots[1] = tender.Lot{ID: "l3", Title: "Лот 3"} }, []string{LotAdded, LotRemoved}, nil},
		{"items", func(x *tender.Tender) {
			x.Items[0].Quantity = "12"
			x.Items = append(x.Items, tender.Item{ID: "i2", Description: "Скоби"})
		}, []string{ItemAdded, ItemAmount}, nil},
		{"after the deadline", func(x *tender.Tender) {
			x.Status = "active.qualification"
			x.Documents = append(x.Documents, tender.Document{ID: "d3", Title: "Протокол.pdf"})
			x.AuctionStart = day(31)
		}, []string{Status}, []string{Auction, DocAdded}},
	}
	for _, c := range cases {
		x := base()
		c.edit(x)
		got := Between(base(), x)
		if !slices.Equal(kinds(got, true), c.important) || !slices.Equal(kinds(got, false), c.minor) {
			t.Errorf("%s: important %v, minor %v; want %v and %v", c.name, kinds(got, true), kinds(got, false), c.important, c.minor)
		}
		for i := 1; i < len(got); i++ {
			if got[i].Important && !got[i-1].Important {
				t.Errorf("%s: an important change stands after a minor one", c.name)
			}
		}
	}
	was, now := base(), base()
	was.Cancellations = []tender.Cancellation{{ID: "c", Status: "pending"}}
	now.Cancellations = []tender.Cancellation{{ID: "c", Status: "unsuccessful"}}
	if got := Between(was, now); len(got) != 1 || got[0].Kind != CancelOff {
		t.Errorf("a cancellation that fell through: %+v", got)
	}
	was.Lots[0].AuctionStart, now.Lots[0].AuctionStart, now.Lots[1].AuctionStart = day(30), day(31), day(30)
	if got := Between(was, now); len(got) != 3 || got[0].Kind != CancelOff || got[1].Kind != LotAuction || !got[1].Important {
		t.Errorf("a moved auction of one lot: %+v", got)
	}
	vat := func(tenderVAT, lotVAT bool) *tender.Tender {
		x := base()
		x.Value = &tender.Money{Cents: 300, Currency: "UAH", VAT: tenderVAT}
		for i := range x.Lots {
			x.Lots[i].Value = &tender.Money{Cents: 150, Currency: "UAH", VAT: lotVAT}
		}
		return x
	}
	if got := Between(vat(false, false), vat(true, true)); len(got) != 1 || got[0].Kind != Value {
		t.Errorf("a change of VAT is repeated for each lot: %+v", got)
	}
	if got := Between(vat(false, false), vat(false, true)); len(got) != 2 || got[0].Kind != LotValue {
		t.Errorf("a change of VAT of the lots alone: %+v", got)
	}
	x := base()
	x.Status, x.Cancellations = "cancelled", []tender.Cancellation{{ID: "c", Reason: "Немає потреби"}}
	if got := Between(base(), x); got[0].Subject != "Немає потреби" {
		t.Errorf("the reason is missing: %+v", got)
	}
}
