// Package web serves the board. Pages are complete HTML made on the server and
// contain no scripts at all, which lets the browser be told to run none.
package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"html/template"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vovaddk/tenderwatch/internal/board"
	"github.com/vovaddk/tenderwatch/internal/i18n"
	"github.com/vovaddk/tenderwatch/internal/match"
	"github.com/vovaddk/tenderwatch/internal/rules"
	"github.com/vovaddk/tenderwatch/internal/users"
)

//go:embed static all:templates
var files embed.FS

type Options struct {
	DB          *pgxpool.Pool
	Users       *users.Service
	Rules       *rules.Service
	Board       *board.Service
	Tok         *match.Tokenizer
	Loc         *time.Location
	Now         func() time.Time
	Log         *slog.Logger
	PublicURL   string        // address people open, such as https://tenders.example
	BotName     func() string // the bot's @name without the sign; empty while unknown
	Demo        string        // shown on the login page of the demo
	BehindProxy bool          // believe X-Forwarded-For
}

type Server struct {
	Options
	pages  map[string]map[string]*template.Template // language, page
	assets map[string]string                        // file name to address with a hash
	secure bool
}

func New(o Options) (*Server, error) {
	s := &Server{Options: o, secure: strings.HasPrefix(o.PublicURL, "https://"), assets: map[string]string{}}
	entries, err := fs.ReadDir(files, "static")
	if err != nil {
		return nil, err
	}
	// One hash covers all files, so the style sheet can name its fonts simply.
	h := sha256.New()
	for _, e := range entries {
		raw, err := files.ReadFile("static/" + e.Name())
		if err != nil {
			return nil, err
		}
		_, _ = h.Write(raw)
	}
	version := hex.EncodeToString(h.Sum(nil)[:6])
	for _, e := range entries {
		s.assets[e.Name()] = "/static/" + version + "/" + e.Name()
	}
	s.pages = map[string]map[string]*template.Template{}
	for _, lang := range []string{"uk", "en"} {
		if s.pages[lang], err = s.parse(i18n.Printer{Lang: lang, Loc: o.Loc}); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Server) parse(p i18n.Printer) (map[string]*template.Template, error) {
	base, err := template.New("").Funcs(s.funcs(p)).ParseFS(files, "templates/_*.html")
	if err != nil {
		return nil, err
	}
	names, err := fs.Glob(files, "templates/[a-z]*.html")
	if err != nil {
		return nil, err
	}
	out := map[string]*template.Template{}
	for _, name := range names {
		t, err := base.Clone()
		if err != nil {
			return nil, err
		}
		if t, err = t.ParseFS(files, name); err != nil {
			return nil, err
		}
		out[strings.TrimSuffix(path.Base(name), ".html")] = t
	}
	return out, nil
}

// Handler returns the whole site.
func (s *Server) Handler() (http.Handler, error) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("GET /static/{hash}/{name}", s.static)
	mux.HandleFunc("GET /login", s.loginForm)
	mux.HandleFunc("POST /login", s.login)
	mux.HandleFunc("GET /calendar/feed/{file}", s.calendarFeed)

	page := func(pattern string, h func(*request)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if q := s.enter(w, r); q != nil {
				h(q)
			}
		})
	}
	page("POST /logout", s.logout)
	page("GET /{$}", s.boardPage)
	aTender := func(show func(*request)) func(*request) {
		return func(q *request) {
			if !tenderID.MatchString(q.r.PathValue("id")) {
				q.fail(http.StatusNotFound)
				return
			}
			show(q)
		}
	}
	page("GET /tenders/{id}", aTender(s.tenderPage))
	page("POST /tenders/{id}/decide", aTender(s.decide))
	page("POST /tenders/{id}/note", aTender(s.note))
	page("GET /calendar", s.calendarPage)
	page("GET /calendar.ics", s.calendarFile)
	page("GET /rules", s.rulesPage)
	page("GET /rules/new", s.newRule)
	page("GET /rules/{id}", s.editRule)
	page("POST /rules/check", s.checkRule)
	page("POST /rules/save", s.saveRule)
	page("POST /rules/{id}/delete", s.deleteRule)
	page("GET /channels", s.channelsPage)
	page("GET /channels/new", s.newChannel)
	page("GET /channels/{id}", s.editChannel)
	page("POST /channels/save", s.saveChannel)
	page("POST /channels/{id}/link", s.linkChannel)
	page("POST /channels/{id}/test", s.testChannel)
	page("POST /channels/{id}/delete", s.deleteChannel)
	page("GET /status", s.statusPage)
	page("POST /status/{id}/{action}", s.settleDoubt)
	page("GET /settings", s.settingsPage)
	page("POST /settings/lang", s.setLang)
	page("POST /settings/password", s.setPassword)
	page("POST /settings/calendar", s.setCalendar)
	page("GET /", func(q *request) { q.fail(http.StatusNotFound) })

	// A form on another site cannot act for a signed-in person: browsers say
	// where a request comes from, and foreign ones are refused here.
	cross := http.NewCrossOriginProtection()
	if s.PublicURL != "" {
		if err := cross.AddTrustedOrigin(s.PublicURL); err != nil {
			return nil, err
		}
	}
	return s.guard(cross.Handler(mux)), nil
}

const maxBody = 256 << 10

func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; font-src 'self'; img-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Permissions-Policy", "camera=(), geolocation=(), microphone=()")
		h.Set("Cache-Control", "no-store")
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		defer func() {
			if v := recover(); v != nil {
				if err, ok := v.(error); ok && errors.Is(err, http.ErrAbortHandler) {
					panic(v)
				}
				s.Log.Error("panic", "path", r.URL.Path, "value", v)
				http.Error(w, "internal error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if err := s.DB.Ping(ctx); err != nil {
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	_, _ = w.Write([]byte("ok\n"))
}

func (s *Server) static(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if s.assets[name] != r.URL.Path {
		http.NotFound(w, r)
		return
	}
	raw, err := files.ReadFile("static/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	types := map[string]string{".css": "text/css; charset=utf-8", ".woff2": "font/woff2", ".svg": "image/svg+xml", ".txt": "text/plain; charset=utf-8"}
	w.Header().Set("Content-Type", types[path.Ext(name)])
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	_, _ = w.Write(raw) //nolint:gosec // a file built into the program
}

// request is one call of a signed-in person.
type request struct {
	s     *Server
	w     http.ResponseWriter
	r     *http.Request
	ctx   context.Context
	user  users.User
	token string
	i18n.Printer
}

func (s *Server) cookieName() string {
	if s.secure {
		return "__Host-tenderwatch"
	}
	return "tenderwatch"
}

func (s *Server) cookie(value string, age time.Duration) *http.Cookie {
	c := &http.Cookie{Name: s.cookieName(), Value: value, Path: "/", HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteLaxMode, MaxAge: int(age / time.Second)} //nolint:gosec // Secure is off only when PUBLIC_URL is plain http
	if age <= 0 {
		c.MaxAge = -1
	}
	return c
}

func (s *Server) enter(w http.ResponseWriter, r *http.Request) *request {
	var token string
	if c, err := r.Cookie(s.cookieName()); err == nil {
		token = c.Value
	}
	u, err := s.Users.BySession(r.Context(), token)
	if errors.Is(err, users.ErrDenied) {
		to := "/login"
		if r.Method == http.MethodGet && r.URL.Path != "/" && localPath.MatchString(r.URL.Path) {
			to += "?next=" + url.QueryEscape(r.URL.Path)
		}
		http.Redirect(w, r, to, http.StatusSeeOther)
		return nil
	}
	q := &request{s: s, w: w, r: r, ctx: r.Context(), user: u, token: token, Printer: i18n.Printer{Lang: u.Lang, Loc: s.Loc}}
	if err != nil {
		q.Lang = "uk"
		q.broken(err)
		return nil
	}
	if r.Method == http.MethodPost {
		if err := r.ParseForm(); err != nil {
			q.fail(http.StatusBadRequest)
			return nil
		}
	}
	return q
}

// localPath describes addresses the login page may lead to. Without slashes in
// a row or dots there is no way to name another site.
var localPath = regexp.MustCompile(`^(/[a-zA-Z0-9_-]+)+$`)

// page is what every template receives.
type page struct {
	Title string
	Lang  string
	User  users.User // empty on the login page
	Nav   string     // the current section
	Now   time.Time
	OK    string // confirmation of what has just been done
	Error string
	Body  any
}

func (q *request) render(status int, name, nav, title string, body any) {
	q.renderWith(status, name, nav, title, body, "")
}

func (q *request) renderWith(status int, name, nav, title string, body any, problem string) {
	p := page{Title: title, Lang: q.Lang, User: q.user, Nav: nav, Now: q.s.Now(), Body: body, Error: problem}
	// The address carries only the name of a message, never its text.
	if key := "ok." + q.r.URL.Query().Get("ok"); i18n.Has(key) && q.r.Method == http.MethodGet {
		p.OK = q.T(key)
	}
	q.s.write(q.w, status, name, p)
}

func (s *Server) write(w http.ResponseWriter, status int, name string, p page) {
	var b bytes.Buffer
	if err := s.pages[p.Lang][name].ExecuteTemplate(&b, "layout", p); err != nil {
		s.Log.Error("template", "page", name, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = b.WriteTo(w)
}

// fail shows a plain error page; broken also writes the cause to the log.
func (q *request) fail(status int) {
	key := map[int]string{http.StatusNotFound: "error.not_found", http.StatusBadRequest: "error.bad_request"}[status]
	if key == "" {
		key = "error.internal"
	}
	q.render(status, "error", "", q.T(key), q.T(key+"_hint"))
}

func (q *request) broken(err error) {
	if q.ctx.Err() == nil {
		q.s.Log.Error("request", "path", q.r.URL.Path, "error", err)
	}
	q.fail(http.StatusInternalServerError)
}

// done redirects after a successful POST, so that reloading repeats nothing.
func (q *request) done(to, message string) {
	if message != "" {
		sep := "?"
		if strings.Contains(to, "?") {
			sep = "&"
		}
		to += sep + "ok=" + message
	}
	http.Redirect(q.w, q.r, to, http.StatusSeeOther) //nolint:gosec // callers build "to" from fixed paths and parsed filters
}

// form returns a field in the shape the database accepts.
func (q *request) form(name string) string { return clean(q.r.PostForm.Get(name)) }

var fieldFixes = strings.NewReplacer("\x00", "", "\r\n", "\n")

func clean(v string) string { return strings.TrimSpace(fieldFixes.Replace(strings.ToValidUTF8(v, ""))) }

// ---- signing in ----

func (s *Server) guestPrinter(r *http.Request) i18n.Printer {
	lang := "en"
	if v := r.URL.Query().Get("lang"); i18n.Supported(v) {
		lang = v
	} else if v := r.PostFormValue("lang"); r.Method == http.MethodPost && i18n.Supported(v) {
		lang = v
	} else if strings.Contains(strings.ToLower(r.Header.Get("Accept-Language")), "uk") {
		lang = "uk"
	}
	return i18n.Printer{Lang: lang, Loc: s.Loc}
}

type loginBody struct{ Next, Login, Demo string }

func (s *Server) loginForm(w http.ResponseWriter, r *http.Request) {
	p := s.guestPrinter(r)
	next := r.URL.Query().Get("next")
	if !localPath.MatchString(next) {
		next = ""
	}
	s.write(w, http.StatusOK, "login", page{Title: p.T("login.title"), Lang: p.Lang, Now: s.Now(), Body: loginBody{Next: next, Demo: s.Demo}})
}

// visitor returns the caller's address. The header is believed only when the
// owner says a proxy sets it, and then only its last entry: the proxy wrote that
// one, everything before it came from the visitor.
func (s *Server) visitor(r *http.Request) string {
	if list := r.Header.Values("X-Forwarded-For"); s.BehindProxy && len(list) > 0 {
		last := list[len(list)-1]
		return strings.TrimSpace(last[strings.LastIndexByte(last, ',')+1:])
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return host
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	p := s.guestPrinter(r)
	next, login := r.PostFormValue("next"), clean(r.PostFormValue("login"))
	if !localPath.MatchString(next) {
		next = ""
	}
	token, err := s.Users.Login(r.Context(), login, r.PostFormValue("password"), s.visitor(r))
	if err != nil {
		status, key := http.StatusUnprocessableEntity, "login.denied"
		switch {
		case errors.Is(err, users.ErrWait):
			status, key = http.StatusTooManyRequests, "login.wait"
		case !errors.Is(err, users.ErrDenied):
			s.Log.Error("login", "error", err)
			status, key = http.StatusInternalServerError, "error.internal"
		}
		s.write(w, status, "login", page{Title: p.T("login.title"), Lang: p.Lang, Now: s.Now(), Error: p.T(key), Body: loginBody{next, login, s.Demo}})
		return
	}
	http.SetCookie(w, s.cookie(token, users.SessionTime))
	if next == "" {
		next = "/"
	}
	http.Redirect(w, r, next, http.StatusSeeOther) //nolint:gosec // localPath lets only our own pages through
}

func (s *Server) logout(q *request) {
	if err := s.Users.Logout(q.ctx, q.token); err != nil {
		q.broken(err)
		return
	}
	http.SetCookie(q.w, s.cookie("", 0))
	http.Redirect(q.w, q.r, "/login", http.StatusSeeOther)
}
