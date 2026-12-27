package app

import (
	"strings"
	"testing"
	"time"
)

func TestLoad(t *testing.T) {
	load := func(kv ...string) (Config, error) {
		m := map[string]string{"DATABASE_URL": "postgres://x"}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return Load(func(k string) string { return m[k] })
	}
	c, err := load()
	if err != nil || c.Listen != "127.0.0.1:8080" || c.PublicURL != "http://localhost:8080" || c.Backfill != 7*24*time.Hour || c.Keep != 180*24*time.Hour {
		t.Errorf("%+v %v", c, err)
	}
	if c, err := load("PUBLIC_URL", "https://tenders.example/", "BEHIND_PROXY", "1"); err != nil || c.PublicURL != "https://tenders.example" || !c.BehindProxy {
		t.Errorf("%+v %v", c, err)
	}
	if c, err := load("PUBLIC_URL", "https://tenders.example", "BEHIND_PROXY", "0"); err != nil || c.BehindProxy {
		t.Errorf("%+v %v", c, err)
	}
	if _, err := load("PUBLIC_URL", "https://tenders.example"); err == nil || !strings.Contains(err.Error(), "BEHIND_PROXY") {
		t.Errorf("https without a word about the proxy: %v", err)
	}
	for _, bad := range [][]string{{"DATABASE_URL", ""}, {"PUBLIC_URL", "tenders.example"}, {"PUBLIC_URL", "https://x/board"}, {"PUBLIC_URL", "ftp://x"}, {"BEHIND_PROXY", "yes"}, {"BACKFILL_DAYS", "0"}, {"BACKFILL_DAYS", "week"}, {"KEEP_DAYS", "1"}} {
		if _, err := load(bad...); err == nil || !strings.Contains(err.Error(), bad[0]) {
			t.Errorf("%v: %v", bad, err)
		}
	}
}
