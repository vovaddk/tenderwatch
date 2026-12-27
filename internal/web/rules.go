package web

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/vovaddk/tenderwatch/internal/match"
	"github.com/vovaddk/tenderwatch/internal/rules"
	"github.com/vovaddk/tenderwatch/internal/tender"
)

// ruleForm keeps the fields as they were typed, so a mistake loses nothing.
type ruleForm struct {
	ID                                      int64
	Name, Words, Minus, Codes, ExcludeCodes string
	Buyers, MinAmount, MaxAmount            string
	Combine, Scope                          string
	Regions, Methods                        []string
	Channels                                []int64
	Active                                  bool
	Weeks                                   int
	Checked                                 string // fingerprint of the wording that was tried
	ErrField, ErrText                       string
}

func (f ruleForm) HasRegion(v string) bool { return slices.Contains(f.Regions, v) }
func (f ruleForm) HasMethod(v string) bool { return slices.Contains(f.Methods, v) }
func (f ruleForm) HasChannel(id int64) bool {
	return slices.Contains(f.Channels, id)
}

type ruleBody struct {
	Form     ruleForm
	Regions  []string
	Methods  []string
	Channels []named
	Weeks    []int
	Preview  *rules.Preview
	Terms    []termCount
	CanSave  bool // these exact conditions have been tried, or did not change
}

type termCount struct {
	Term  string
	Count int
	Code  bool
}

var previewWeeks = []int{1, 2, 4, 8}

func lines(s string) []string {
	var out []string
	for l := range strings.SplitSeq(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

func (q *request) readRule() ruleForm {
	v := q.r.PostForm
	f := ruleForm{
		Name: q.form("name"), Words: q.form("words"), Minus: q.form("minus"), Codes: q.form("codes"), ExcludeCodes: q.form("excludeCodes"),
		Buyers: q.form("buyers"), MinAmount: q.form("minAmount"), MaxAmount: q.form("maxAmount"), Combine: q.form("combine"), Scope: q.form("scope"),
		Regions: v["regions"], Methods: v["methods"], Active: v.Get("active") == "1", Checked: q.form("checked"),
	}
	f.ID, _ = strconv.ParseInt(q.form("id"), 10, 64)
	f.Weeks, _ = strconv.Atoi(q.form("weeks"))
	if !slices.Contains(previewWeeks, f.Weeks) {
		f.Weeks = 4
	}
	for _, c := range v["channels"] {
		if id, err := strconv.ParseInt(c, 10, 64); err == nil {
			f.Channels = append(f.Channels, id)
		}
	}
	return f
}

// parseAmount reads "1 500 000,50" as hundredths of a hryvnia.
func parseAmount(s string) (int64, bool) {
	s = strings.NewReplacer(" ", "", "\u00a0", "", "\u202f", "", ",", ".").Replace(s)
	if s == "" {
		return 0, true
	}
	whole, frac, _ := strings.Cut(s, ".")
	if len(whole) == 0 || len(whole) > 13 || len(frac) > 2 || strings.Trim(whole+frac, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.ParseInt(whole+(frac + "00")[:2], 10, 64)
	return n, err == nil
}

func amountText(cents int64) string {
	if cents == 0 {
		return ""
	}
	s := strconv.FormatInt(cents/100, 10)
	if c := cents % 100; c != 0 {
		s += "," + (strconv.FormatInt(c+100, 10))[1:]
	}
	return s
}

// compile checks the form. On a mistake it fills ErrField and ErrText.
func (q *request) compile(f *ruleForm) (match.Rule, bool) {
	bad := func(field, text string) (match.Rule, bool) {
		f.ErrField, f.ErrText = field, text
		return match.Rule{}, false
	}
	if n := len([]rune(f.Name)); n == 0 || n > 100 {
		return bad("name", q.T("rule.err.name"))
	}
	spec := match.Rule{
		Words: lines(f.Words), Minus: lines(f.Minus), Codes: lines(f.Codes), ExcludeCodes: lines(f.ExcludeCodes),
		Buyers: lines(f.Buyers), Combine: f.Combine, Scope: f.Scope, Regions: f.Regions, Methods: f.Methods,
	}
	var ok bool
	if spec.MinCents, ok = parseAmount(f.MinAmount); !ok {
		return bad("minAmount", q.T("rule.err.amount"))
	}
	if spec.MaxCents, ok = parseAmount(f.MaxAmount); !ok {
		return bad("maxAmount", q.T("rule.err.amount"))
	}
	c, err := q.s.Tok.Compile(spec)
	var fe *match.FieldError
	if errors.As(err, &fe) {
		text := q.T("rule.err." + fe.Code)
		if fe.Value != "" {
			text += ": " + fe.Value
		}
		return bad(fe.Field, text)
	}
	return c.Rule, err == nil
}

// fingerprint identifies the conditions of a rule, without its name and channels.
func fingerprint(r match.Rule) string {
	raw, _ := json.Marshal(r)
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:8])
}

func formOf(r rules.Rule) ruleForm {
	s := r.Spec
	join := func(v []string) string { return strings.Join(v, "\n") }
	return ruleForm{
		ID: r.ID, Name: r.Name, Words: join(s.Words), Minus: join(s.Minus), Codes: join(s.Codes), ExcludeCodes: join(s.ExcludeCodes), Buyers: join(s.Buyers),
		MinAmount: amountText(s.MinCents), MaxAmount: amountText(s.MaxCents), Combine: s.Combine, Scope: s.Scope, Regions: s.Regions, Methods: s.Methods,
		Channels: r.Channels, Active: r.Active, Weeks: 4,
	}
}

func (q *request) channelNames() ([]named, error) {
	rows, err := q.s.DB.Query(q.ctx, `SELECT id, name FROM channels ORDER BY name, id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[named])
}

func (q *request) showRule(status int, b ruleBody, problem string) {
	var err error
	if b.Channels, err = q.channelNames(); err != nil {
		q.broken(err)
		return
	}
	b.Regions, b.Methods, b.Weeks = tender.RegionNames, tender.Methods, previewWeeks
	title := q.T("rules.new")
	if b.Form.ID != 0 {
		title = q.T("rules.edit")
	}
	q.renderWith(status, "rule", "rules", title, b, problem)
}

type ruleRow struct {
	rules.Rule
	Found, New int
	Channels   []string
}

func (s *Server) rulesPage(q *request) {
	rows, err := s.DB.Query(q.ctx, `SELECT r.id, r.name, r.spec, r.active,
		(SELECT count(*) FROM matches m WHERE m.rule_id = r.id AND m.current),
		(SELECT count(*) FROM matches m JOIN board b USING (tender_id) JOIN tenders t ON t.id = b.tender_id WHERE m.rule_id = r.id AND b.state = 'new' AND `+openNow+`),
		ARRAY(SELECT c.name FROM rule_channels rc JOIN channels c ON c.id = rc.channel_id WHERE rc.rule_id = r.id ORDER BY 1)
		FROM rules r WHERE r.deleted_at IS NULL ORDER BY r.name, r.id`, pgx.NamedArgs{"now": s.Now()})
	if err != nil {
		q.broken(err)
		return
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ruleRow, error) {
		var x ruleRow
		return x, r.Scan(&x.ID, &x.Name, &x.Spec, &x.Active, &x.Found, &x.New, &x.Channels)
	})
	if err != nil {
		q.broken(err)
		return
	}
	q.render(http.StatusOK, "rules", "rules", q.T("nav.rules"), list)
}

func (s *Server) newRule(q *request) {
	names, err := q.channelNames()
	if err != nil {
		q.broken(err)
		return
	}
	f := ruleForm{Active: true, Weeks: 4, Combine: match.CombineAny, Scope: match.ScopeMain}
	for _, c := range names {
		f.Channels = append(f.Channels, c.ID)
	}
	q.showRule(http.StatusOK, ruleBody{Form: f}, "")
}

// storedRule reads the rule from the address or answers "not found".
func (q *request) storedRule(id int64) (rules.Rule, bool) {
	r, err := q.s.Rules.Get(q.ctx, id)
	if errors.Is(err, rules.ErrNotFound) {
		q.fail(http.StatusNotFound)
		return r, false
	}
	if err != nil {
		q.broken(err)
		return r, false
	}
	return r, true
}

func (q *request) pathID() int64 {
	id, err := strconv.ParseInt(q.r.PathValue("id"), 10, 64)
	if err != nil {
		return -1
	}
	return id
}

func (s *Server) editRule(q *request) {
	r, ok := q.storedRule(q.pathID())
	if !ok {
		return
	}
	f := formOf(r)
	if c, err := s.Tok.Compile(r.Spec); err == nil {
		f.Checked = fingerprint(c.Rule)
	}
	q.showRule(http.StatusOK, ruleBody{Form: f, CanSave: true}, "")
}

func (s *Server) checkRule(q *request) { q.tryRule("") }

// tryRule shows what the rule would have found.
func (q *request) tryRule(problem string) {
	f := q.readRule()
	spec, ok := q.compile(&f)
	if !ok {
		q.showRule(http.StatusUnprocessableEntity, ruleBody{Form: f}, "")
		return
	}
	p, err := q.s.Rules.Preview(q.ctx, spec, f.Weeks)
	if err != nil {
		q.broken(err)
		return
	}
	f.Checked = fingerprint(spec)
	b := ruleBody{Form: f, Preview: &p, CanSave: true}
	for _, w := range spec.Words {
		b.Terms = append(b.Terms, termCount{w, p.TermFound[w], false})
	}
	for _, c := range spec.Codes {
		b.Terms = append(b.Terms, termCount{c, p.TermFound[c], true})
	}
	q.showRule(http.StatusOK, b, problem)
}

// saveRule accepts only conditions the person has just seen at work. If they
// were edited after the check, the check is shown again instead of saving.
func (s *Server) saveRule(q *request) {
	f := q.readRule()
	spec, ok := q.compile(&f)
	if !ok {
		q.showRule(http.StatusUnprocessableEntity, ruleBody{Form: f}, "")
		return
	}
	if f.Checked != fingerprint(spec) {
		q.tryRule(q.T("rule.changed_since_check"))
		return
	}
	_, n, err := s.Rules.Save(q.ctx, rules.Rule{ID: f.ID, Name: f.Name, Spec: spec, Active: f.Active, Channels: f.Channels}, q.user.ID)
	if errors.Is(err, rules.ErrNotFound) {
		q.fail(http.StatusNotFound)
		return
	}
	if err != nil {
		q.broken(err)
		return
	}
	if n == 0 {
		q.done("/rules", "rule_empty")
		return
	}
	q.done("/rules", "rule")
}

func (s *Server) deleteRule(q *request) {
	err := s.Rules.Delete(q.ctx, q.pathID())
	if errors.Is(err, rules.ErrNotFound) {
		q.fail(http.StatusNotFound)
		return
	}
	if err != nil {
		q.broken(err)
		return
	}
	q.done("/rules", "rule_deleted")
}
