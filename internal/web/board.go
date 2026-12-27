package web

import (
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/vovaddk/tenderwatch/internal/board"
	"github.com/vovaddk/tenderwatch/internal/diff"
	"github.com/vovaddk/tenderwatch/internal/match"
	"github.com/vovaddk/tenderwatch/internal/tender"
	"github.com/vovaddk/tenderwatch/internal/users"
)

const perPage = 50

// boardFilter is the part of the board a person looks at.
type boardFilter struct {
	Tab      string // new, taken, dismissed, all
	Query    string
	Rule     int64
	Assignee int64
	Past     bool // also show tenders that no longer accept offers
	Page     int
}

var tabs = []string{"new", "taken", "dismissed", "all"}

func readFilter(v url.Values) boardFilter {
	f := boardFilter{Tab: v.Get("tab"), Query: strings.TrimSpace(v.Get("q")), Past: v.Get("past") == "1"}
	if !slices.Contains(tabs, f.Tab) {
		f.Tab = "new"
	}
	if r := []rune(f.Query); len(r) > 200 {
		f.Query = string(r[:200])
	}
	f.Query = strings.ToValidUTF8(strings.ReplaceAll(f.Query, "\x00", ""), "")
	f.Rule, _ = strconv.ParseInt(v.Get("rule"), 10, 64)
	f.Assignee, _ = strconv.ParseInt(v.Get("who"), 10, 64)
	f.Page, _ = strconv.Atoi(v.Get("page"))
	f.Page = min(max(f.Page, 1), 10_000)
	return f
}

// URL writes the filter back as an address, always one of our own pages.
func (f boardFilter) URL() string {
	v := url.Values{}
	if f.Tab != "new" {
		v.Set("tab", f.Tab)
	}
	if f.Query != "" {
		v.Set("q", f.Query)
	}
	if f.Rule != 0 {
		v.Set("rule", strconv.FormatInt(f.Rule, 10))
	}
	if f.Assignee != 0 {
		v.Set("who", strconv.FormatInt(f.Assignee, 10))
	}
	if f.Past {
		v.Set("past", "1")
	}
	if f.Page > 1 {
		v.Set("page", strconv.Itoa(f.Page))
	}
	if len(v) == 0 {
		return "/"
	}
	return "/?" + v.Encode()
}

func (f boardFilter) WithTab(tab string) string { f.Tab, f.Page = tab, 1; return f.URL() }
func (f boardFilter) WithPage(n int) string     { f.Page = n; return f.URL() }
func (f boardFilter) WithPast() string          { f.Past, f.Page = true, 1; return f.URL() }

func (f boardFilter) Cleared() string { return boardFilter{Tab: f.Tab, Past: f.Past}.URL() }

// Narrowed reports whether anything besides the tab hides tenders.
func (f boardFilter) Narrowed() bool { return f.Query != "" || f.Rule != 0 || f.Assignee != 0 }

// why is a rule that found the tender.
type why struct {
	Rule    string       `json:"rule"`
	RuleID  int64        `json:"ruleId"` // zero when the rule was deleted
	Current bool         `json:"current"`
	Result  match.Result `json:"result"`
}

type boardRow struct {
	T      *tender.Tender
	Entry  board.Entry
	Open   bool
	Notes  int
	Recent int // important changes of the last days
	Why    []why
	Back   string // the board page to return to
	Me     int64
}

type boardGroup struct {
	Day     time.Time
	Weekday string
	Month   string
	Past    bool
	NoDate  bool
	Rows    []boardRow
}

type boardBody struct {
	Filter     boardFilter
	Tabs       []string
	Counts     map[string]int
	Groups     []boardGroup
	Rules      []named
	People     []users.User
	Prev, Next int
	HasRules   bool
	HiddenPast int
}

type named struct {
	ID   int64
	Name string
}

const openNow = `(t.status IN ('active.enquiries', 'active.tendering') AND (t.tender_end IS NULL OR t.tender_end > @now))`

// numberQuery recognises a tender number or its beginning.
var numberQuery = regexp.MustCompile(`(?i)^UA-(P-)?\d`)

// conditions of the filter besides the tab and the past ones.
func (q *request) conditions(f boardFilter) (string, pgx.NamedArgs) {
	args := pgx.NamedArgs{"now": q.s.Now()}
	sql := "true"
	if f.Rule != 0 {
		sql += ` AND EXISTS (SELECT FROM matches m WHERE m.tender_id = t.id AND m.rule_id = @rule)`
		args["rule"] = f.Rule
	}
	if f.Assignee != 0 {
		sql += ` AND b.assignee_id = @who`
		args["who"] = f.Assignee
	}
	if numberQuery.MatchString(f.Query) {
		sql += ` AND starts_with(upper(t.number), upper(@q))`
		args["q"] = f.Query
	} else if f.Query != "" {
		// Words are looked up the way rules do it, in any form; numbers and names
		// of buyers as they are written. The collation is named because a database
		// created with the "C" locale does not know capital Cyrillic letters.
		sql += ` AND (t.doc->'buyer'->>'code' = @q
			OR position(lower(@q COLLATE "und-x-icu") IN lower(t.doc->'buyer'->>'name' COLLATE "und-x-icu")) > 0`
		args["q"] = f.Query
		words := ""
		for i, tok := range q.s.Tok.Tokens(f.Query) {
			if i == 10 {
				break
			}
			key := "k" + strconv.Itoa(i)
			words += ` AND t.keys && @` + key + `::text[]`
			args[key] = tok.Keys
		}
		if words != "" {
			sql += ` OR (true` + words + `)`
		}
		sql += `)`
	}
	return sql, args
}

func (s *Server) boardPage(q *request) {
	f := readFilter(q.r.URL.Query())
	cond, args := q.conditions(f)
	body := boardBody{Filter: f, Tabs: tabs, Counts: map[string]int{}}

	rows, err := s.DB.Query(q.ctx, `SELECT b.state, count(*) FILTER (WHERE `+openNow+`), count(*) FROM board b JOIN tenders t ON t.id = b.tender_id WHERE `+cond+` GROUP BY 1`, args)
	if err != nil {
		q.broken(err)
		return
	}
	var state string
	var open, total int
	past := map[string]int{}
	if _, err = pgx.ForEachRow(rows, []any{&state, &open, &total}, func() error {
		n := open
		if f.Past || state == "taken" { // work goes on after the deadline
			n = total
		}
		body.Counts[state] = n
		body.Counts["all"] += n
		past[state] = total - n
		past["all"] += total - n
		return nil
	}); err != nil {
		q.broken(err)
		return
	}
	body.HiddenPast = past[f.Tab]

	if f.Tab != "all" {
		cond += ` AND b.state = @tab`
		args["tab"] = f.Tab
	}
	if !f.Past {
		cond += ` AND (b.state = 'taken' OR ` + openNow + `)`
	}
	args["limit"], args["skip"] = perPage+1, (f.Page-1)*perPage
	list, err := q.boardRows(cond+` ORDER BY `+openNow+` DESC, CASE WHEN `+openNow+` THEN t.tender_end END NULLS LAST, t.tender_end DESC NULLS LAST, t.id LIMIT @limit OFFSET @skip`, args)
	if err != nil {
		q.broken(err)
		return
	}
	if len(list) > perPage {
		list, body.Next = list[:perPage], f.Page+1
	}
	if f.Page > 1 {
		body.Prev = f.Page - 1
	}
	for i := range list {
		list[i].Back, list[i].Me = f.URL(), q.user.ID
	}
	body.Groups = q.group(list)

	all, err := s.Rules.List(q.ctx)
	if err != nil {
		q.broken(err)
		return
	}
	for _, r := range all {
		body.Rules = append(body.Rules, named{r.ID, r.Name})
	}
	body.HasRules = len(all) > 0
	if body.People, err = s.Users.List(q.ctx); err != nil {
		q.broken(err)
		return
	}
	q.render(http.StatusOK, "board", "board", q.T("nav.board"), body)
}

// recentDays is how long the board flags an important change.
const recentDays = 3

func (q *request) boardRows(where string, args pgx.NamedArgs) ([]boardRow, error) {
	args["recent"] = q.s.Now().AddDate(0, 0, -recentDays)
	rows, err := q.s.DB.Query(q.ctx, `SELECT t.doc - 'description' - 'documents', b.state, coalesce(b.assignee_id, 0), coalesce(u.name, ''), b.version, `+openNow+`,
		(SELECT count(*) FROM board_log l WHERE l.tender_id = t.id AND l.action = 'note'),
		(SELECT count(*) FROM changes c WHERE c.tender_id = t.id AND c.important AND c.modified > @recent),
		coalesce((SELECT jsonb_agg(jsonb_build_object('rule', r.name, 'ruleId', CASE WHEN r.deleted_at IS NULL THEN r.id ELSE 0 END, 'current', m.current, 'result', m.result) ORDER BY m.current DESC, m.matched_at, r.id)
			FROM matches m JOIN rules r ON r.id = m.rule_id WHERE m.tender_id = t.id), '[]')
		FROM board b JOIN tenders t ON t.id = b.tender_id LEFT JOIN users u ON u.id = b.assignee_id WHERE `+where, args)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (boardRow, error) {
		x := boardRow{T: &tender.Tender{}}
		return x, r.Scan(x.T, &x.Entry.State, &x.Entry.Assignee, &x.Entry.Name, &x.Entry.Version, &x.Open, &x.Notes, &x.Recent, &x.Why)
	})
}

// group splits sorted rows by the day of the deadline, as a timetable does.
func (q *request) group(rows []boardRow) []boardGroup {
	var out []boardGroup
	for _, r := range rows {
		g := boardGroup{Past: !r.Open, NoDate: r.Open && r.T.TenderEnd == nil}
		if r.Open && r.T.TenderEnd != nil {
			local := r.T.TenderEnd.In(q.Loc)
			g.Day = time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, q.Loc)
			g.Weekday = q.T("weekday." + strconv.Itoa(int(g.Day.Weekday())))
			g.Month = q.T("month_of." + strconv.Itoa(int(g.Day.Month())))
		}
		if n := len(out); n == 0 || !out[n-1].Day.Equal(g.Day) || out[n-1].Past != g.Past || out[n-1].NoDate != g.NoDate {
			out = append(out, g)
		}
		last := &out[len(out)-1]
		last.Rows = append(last.Rows, r)
	}
	return out
}

var tenderID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// changesShown keeps a tender that is edited without end openable.
const changesShown = 300

type version struct {
	Modified         time.Time
	Important, Minor []diff.Change
}

type tenderBody struct {
	Row       boardRow
	T         *tender.Tender
	Log       []board.Record
	Versions  []version
	Minor     int
	Older     bool // there are more changes than shown
	People    []users.User
	Docs      []tender.Document
	Signs     int
	FirstSeen time.Time
	Note      string // kept when saving failed
	MaxNote   int
	Me        int64
}

func (s *Server) tenderPage(q *request) { q.showTender(http.StatusOK, "", "") }

func (q *request) showTender(status int, problem, note string) {
	id := q.r.PathValue("id")
	list, err := q.boardRows(`t.id = @id`, pgx.NamedArgs{"id": id, "now": q.s.Now()})
	if err != nil {
		q.broken(err)
		return
	}
	if len(list) == 0 {
		q.fail(http.StatusNotFound)
		return
	}
	b := tenderBody{Row: list[0], T: &tender.Tender{}, Note: note, MaxNote: board.MaxNote, Me: q.user.ID}
	if err := q.s.DB.QueryRow(q.ctx, `SELECT doc, first_seen_at FROM tenders WHERE id = $1`, id).Scan(b.T, &b.FirstSeen); err != nil {
		q.broken(err)
		return
	}
	if b.Log, err = q.s.Board.Log(q.ctx, id); err != nil {
		q.broken(err)
		return
	}
	if b.People, err = q.s.Users.List(q.ctx); err != nil {
		q.broken(err)
		return
	}
	for _, d := range b.T.Documents {
		if diff.Signature(d.Title) {
			b.Signs++
		} else {
			b.Docs = append(b.Docs, d)
		}
	}
	rows, err := q.s.DB.Query(q.ctx, `SELECT modified, data FROM changes WHERE tender_id = $1 ORDER BY modified DESC, ordinal LIMIT $2`, id, changesShown+1)
	if err != nil {
		q.broken(err)
		return
	}
	var at time.Time
	var c diff.Change
	shown := 0
	if _, err := pgx.ForEachRow(rows, []any{&at, &c}, func() error {
		if shown++; shown > changesShown {
			b.Older = true
			return nil
		}
		if n := len(b.Versions); n == 0 || !b.Versions[n-1].Modified.Equal(at) {
			b.Versions = append(b.Versions, version{Modified: at})
		}
		v := &b.Versions[len(b.Versions)-1]
		if c.Important {
			v.Important = append(v.Important, c)
		} else {
			v.Minor = append(v.Minor, c)
			b.Minor++
		}
		c = diff.Change{} // the next one must not inherit omitted fields
		return nil
	}); err != nil {
		q.broken(err)
		return
	}
	q.renderWith(status, "tender", "board", b.T.Title, b, problem)
}

// decide saves "take", "not for us" or a new responsible person.
func (s *Server) decide(q *request) {
	id := q.r.PathValue("id")
	v, err := strconv.Atoi(q.form("version"))
	if err != nil || v < 1 {
		q.fail(http.StatusBadRequest)
		return
	}
	who, _ := strconv.ParseInt(q.form("who"), 10, 64)
	if who != 0 {
		var ok bool
		if err := s.DB.QueryRow(q.ctx, `SELECT EXISTS (SELECT FROM users WHERE id = $1)`, who).Scan(&ok); err != nil {
			q.broken(err)
			return
		}
		if !ok {
			q.fail(http.StatusBadRequest)
			return
		}
	}
	state := q.form("state")
	e, err := s.Board.Decide(q.ctx, id, state, who, v, board.Actor{User: q.user.ID})
	switch {
	case errors.Is(err, board.ErrNotFound):
		q.fail(http.StatusNotFound)
	case errors.Is(err, board.ErrInvalid):
		q.fail(http.StatusBadRequest)
	case errors.Is(err, board.ErrConflict):
		problem := q.T("tender.conflict", q.T("state."+e.State))
		if e.Name != "" {
			problem = q.T("tender.conflict_who", q.T("state."+e.State), e.Name)
		}
		q.showTender(http.StatusConflict, problem, "")
	case err != nil:
		q.broken(err)
	case q.r.PostForm.Has("back"):
		// Only the query is taken over, so the way back is always our own board.
		back, _ := url.Parse(q.form("back"))
		if back == nil {
			back = &url.URL{}
		}
		q.done(readFilter(back.Query()).URL(), state)
	default:
		q.done("/tenders/"+id, state)
	}
}

func (s *Server) note(q *request) {
	id, text := q.r.PathValue("id"), q.form("text")
	err := s.Board.Note(q.ctx, id, text, board.Actor{User: q.user.ID})
	switch {
	case errors.Is(err, board.ErrNotFound):
		q.fail(http.StatusNotFound)
	case errors.Is(err, board.ErrInvalid):
		q.showTender(http.StatusUnprocessableEntity, q.T("tender.note_bad", board.MaxNote), text)
	case err != nil:
		q.broken(err)
	default:
		q.done("/tenders/"+id, "note")
	}
}
