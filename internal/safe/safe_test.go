package safe

import "testing"

func TestText(t *testing.T) {
	cases := map[string]string{
		"Папір А4":                      "Папір А4",
		"рядок\nдругий\tтаб":            "рядок\nдругий таб",
		"invoice\u202efdp.exe":          "invoicefdp.exe",
		"a\u200bb\u2066c\u0000d\u00ade": "abcde",
		"bad\xffutf":                    "badutf",
	}
	for in, want := range cases {
		if got := Text(in); got != want {
			t.Errorf("Text(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLine(t *testing.T) {
	if got := Line("  один \n два  ", 50); got != "один два" {
		t.Errorf("got %q", got)
	}
	if got := Line("абвгдежз", 5); got != "абвг…" {
		t.Errorf("got %q", got)
	}
}

func TestDocumentURL(t *testing.T) {
	good := "https://public-docs.prozorro.gov.ua/get/abc?KeyID=1&Signature=x%2Fy"
	if got := DocumentURL(good); got != good {
		t.Errorf("good link changed to %q", got)
	}
	for _, bad := range []string{
		"http://public-docs.prozorro.gov.ua/get/abc",
		"https://prozorro.gov.ua.evil.example/",
		"https://prozorro.gov.ua@evil.example/",
		"https://user@prozorro.gov.ua/",
		"https://prozorro.gov.ua:8443/",
		"https://evil.example/?u=https://prozorro.gov.ua/",
		"javascript:alert(1)//prozorro.gov.ua",
		"//prozorro.gov.ua/x", "", "https://PROZORRO.GOV.UA%00.evil.example/",
	} {
		if got := DocumentURL(bad); got != "" {
			t.Errorf("DocumentURL(%q) = %q, want it refused", bad, got)
		}
	}
}

func TestTenderURL(t *testing.T) {
	if got := TenderURL("UA-2026-12-24-016009-a"); got != "https://prozorro.gov.ua/tender/UA-2026-12-24-016009-a" {
		t.Errorf("got %q", got)
	}
	for _, bad := range []string{"", "UA-2026-12-24-016009-a/../../x", "UA-2026-12-24-016009-a\n", `UA-1"><script>`} {
		if got := TenderURL(bad); got != "" {
			t.Errorf("TenderURL(%q) = %q", bad, got)
		}
	}
}

func TestInvisibleLetters(t *testing.T) {
	for _, r := range []rune{0x034F, 0x115F, 0x1160, 0x180B, 0x200B, 0x2060, 0xFE0F, 0xE0100} {
		if got := Text("Ноут" + string(r) + "бук"); got != "Ноутбук" {
			t.Errorf("%U stays: %q", r, got)
		}
	}
}

func TestBlanksThatAreNotSpaces(t *testing.T) {
	for _, r := range []rune{0x00A0, 0x2800, 0x3164, 0xFFA0} {
		if got := Text("ремонт" + string(r) + "покрівлі"); got != "ремонт покрівлі" {
			t.Errorf("%U glues or splits words: %q", r, got)
		}
	}
}
