// Package web serves swosh's pages and API: link creation, the preview page,
// the redirect into Swish, the QR code, and the admin pages behind a login.
package web

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Edholm/swosh/internal/auth"
	"github.com/Edholm/swosh/internal/db/sqlc"
	"github.com/Edholm/swosh/internal/linkid"
	"github.com/Edholm/swosh/internal/metrics"
	"github.com/Edholm/swosh/internal/swish"
)

var (
	//go:embed static
	staticFiles embed.FS
	//go:embed templates/*.html
	templateFiles embed.FS
)

const (
	// createAttempts bounds retries when a random id is already taken.
	createAttempts = 10
	maxBodySize    = 64 << 10
)

// Store is the part of the database the site uses.
type Store interface {
	GetSwosh(ctx context.Context, id string) (sqlc.Swosh, error)
	CreateSwosh(ctx context.Context, arg sqlc.CreateSwoshParams) (sqlc.Swosh, error)
	ListSwoshes(ctx context.Context) ([]sqlc.Swosh, error)
	UpdateSwosh(ctx context.Context, arg sqlc.UpdateSwoshParams) (int64, error)
	DeleteSwosh(ctx context.Context, id string) (int64, error)
	DeleteSwoshes(ctx context.Context, ids []string) ([]string, error)
	TouchSwosh(ctx context.Context, arg sqlc.TouchSwoshParams) error
	GetUserByUsername(ctx context.Context, username string) (sqlc.User, error)
}

// QRCoder makes QR codes that the Swish app can scan.
type QRCoder interface {
	PNG(ctx context.Context, p swish.Payment) ([]byte, error)
}

// Config holds what New needs.
type Config struct {
	Store   Store
	QR      QRCoder
	Metrics *metrics.Metrics
	// Scheme and Hostname make up the public URL of links, e.g. https://swosh.me/abc123.
	Scheme   string
	Hostname string
	// SessionKey signs login sessions. When empty, a random key is used.
	SessionKey []byte
}

type server struct {
	Config
	tmpl        map[look]*template.Template
	now         func() time.Time
	newID       func(l lang, forever bool) string
	signer      *auth.Signer
	misses      *missLimiter
	crossOrigin *http.CrossOriginProtection
}

// New returns the handler for the public site.
func New(c Config) http.Handler {
	return newServer(c).routes()
}

func newServer(c Config) *server {
	key := c.SessionKey
	if len(key) == 0 {
		key = auth.RandomKey()
	}
	return &server{
		Config:      c,
		tmpl:        parseTemplates(),
		now:         time.Now,
		newID:       newID,
		signer:      auth.NewSigner(key),
		misses:      newMissLimiter(),
		crossOrigin: http.NewCrossOriginProtection(),
	}
}

func (s *server) routes() http.Handler {
	// The admin pages get their own mux: /admin/{id} and /{id}/qr would
	// conflict in one.
	admin := http.NewServeMux()
	admin.Handle("GET /admin", s.admin("", s.adminList))
	admin.Handle("GET /admin/{$}", s.admin("", s.adminList))
	admin.Handle("GET /admin/{id}", s.admin("", s.adminSingle))
	admin.Handle("POST /admin/{id}", s.admin(auth.Update, s.adminUpdate))
	admin.Handle("POST /admin/{id}/duplicate", s.admin(auth.Update, s.adminDuplicate))
	admin.Handle("DELETE /admin/{id}", s.admin(auth.Delete, s.adminDelete))
	admin.Handle("DELETE /admin", s.admin(auth.Delete, s.adminDeleteMany))
	admin.Handle("DELETE /admin/{$}", s.admin(auth.Delete, s.adminDeleteMany))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("GET /login", s.loginForm)
	mux.HandleFunc("POST /login", s.login)
	mux.HandleFunc("GET /logout", s.logoutForm)
	mux.HandleFunc("POST /logout", s.logout)
	mux.HandleFunc("GET /lang", s.setLang)
	mux.HandleFunc("GET /theme", s.setTheme)
	mux.HandleFunc("POST /api/create", s.create)
	mux.HandleFunc("GET /{id}", s.preview)
	mux.HandleFunc("GET /{id}/redir", s.redirect)
	mux.HandleFunc("GET /{id}/qr", s.qr)

	// Each static file gets its own route: a /js/ prefix route would clash
	// with /{id}/qr.
	static, _ := fs.Sub(staticFiles, "static")
	files := http.FileServerFS(static)
	_ = fs.WalkDir(static, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			mux.HandleFunc("GET /"+p, func(w http.ResponseWriter, r *http.Request) {
				// Embedded files have no modification time, so browsers
				// would fetch the font anew on every page.
				if strings.HasSuffix(p, ".woff2") {
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				}
				files.ServeHTTP(w, r)
			})
		}
		return err
	})
	return securityHeaders(s.instrument(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/admin" || strings.HasPrefix(r.URL.Path, "/admin/") {
			admin.ServeHTTP(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})))
}

// contentSecurityPolicy is the Kotlin service's policy, with rules added for
// forms, framing and <base>. Every script, style and icon is served from
// static, so nothing comes from a CDN.
const contentSecurityPolicy = "default-src 'self'; " +
	"script-src 'self'; " +
	"style-src 'self'; " +
	"img-src 'self' data:; " +
	"font-src 'self'; " +
	"object-src 'none'; " +
	"base-uri 'self'; " +
	"form-action 'self'; " +
	"frame-ancestors 'none'"

// securityHeaders adds the headers Spring Security sent by default, plus
// the Content-Security-Policy, to every response.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		next.ServeHTTP(w, r)
	})
}

// baseURL is the public address of the site, without a trailing slash.
func (s *server) baseURL() string {
	return s.Scheme + "://" + s.Hostname
}

type indexPage struct {
	BaseURL   string
	MaxAmount int
	// LongExpiry is longExpiry in seconds. From it on the message is required.
	LongExpiry int64
	// LoggedIn shows the Admin button.
	LoggedIn bool
}

func (s *server) index(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "index.html", indexPage{BaseURL: s.baseURL(), MaxAmount: maxAmount, LongExpiry: int64(longExpiry / time.Second), LoggedIn: s.currentUser(r) != nil})
}

type previewData struct {
	BaseURL     string
	ID          string
	Payee       string
	Amount      int32
	Description string
	// ExpiresOn is empty for links that never expire.
	ExpiresOn string
	SwishURI  template.URL
	// Hint tells the payer what they may change in Swish, if anything.
	Hint string
}

func (s *server) preview(w http.ResponseWriter, r *http.Request) {
	sw, ok := s.lookup(w, r)
	if !ok {
		return
	}
	l := requestLang(r)
	data := previewData{
		BaseURL: s.baseURL(),
		ID:      sw.ID,
		Payee:   sw.Payee,
		Amount:  sw.Amount,
		// URI escapes everything a browser could misread, and the scheme is fixed.
		SwishURI: template.URL(payment(sw).URI()),
		Hint:     mustTr(l, "preview.hint"),
	}
	if e := editable(sw, l); e != "" {
		data.Hint = mustTr(l, "preview.hint.editable", e)
	}
	if sw.Description != nil {
		data.Description = *sw.Description
	}
	if sw.ExpiresOn != nil {
		data.ExpiresOn = sw.ExpiresOn.UTC().Format(time.RFC3339)
	}
	s.render(w, r, "preview.html", data)
}

func (s *server) redirect(w http.ResponseWriter, r *http.Request) {
	sw, ok := s.lookup(w, r)
	if !ok {
		return
	}
	// http.Redirect would add an HTML body; the Kotlin service sent none.
	w.Header().Set("Location", payment(sw).URI())
	w.WriteHeader(http.StatusTemporaryRedirect)
}

func (s *server) qr(w http.ResponseWriter, r *http.Request) {
	sw, ok := s.lookup(w, r)
	if !ok {
		return
	}
	png, err := s.QR.PNG(r.Context(), payment(sw))
	if err != nil {
		slog.ErrorContext(r.Context(), "fetch QR code", slog.String("id", sw.ID), slog.Any("err", err))
		http.Error(w, "Could not get a QR code from Swish", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	_, _ = w.Write(png)
}

// lookup finds the link named in the path and records the access. For an
// unknown or expired link it shows the not found page, and on a database
// error it answers 500. Clients that have tried too many unknown links get a
// 429, also for links that exist. It reports whether the caller should go on.
func (s *server) lookup(w http.ResponseWriter, r *http.Request) (sqlc.Swosh, bool) {
	id := r.PathValue("id")
	// Paths that can't be links, like /favicon.ico, don't count.
	client, limited := clientNet(r)
	limited = limited && validID.MatchString(id)
	if limited && !s.misses.take(client, s.now()) {
		w.Header().Set("Retry-After", strconv.Itoa(int(missRefill/time.Second)))
		s.renderStatus(w, r, http.StatusTooManyRequests, "toomany.html", nil)
		return sqlc.Swosh{}, false
	}
	sw, err := s.Store.GetSwosh(r.Context(), id)
	expired := err == nil && sw.ExpiresOn != nil && !sw.ExpiresOn.After(s.now())
	if limited && !expired && !errors.Is(err, pgx.ErrNoRows) {
		s.misses.refund(client)
	}
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		slog.ErrorContext(r.Context(), "get link", slog.String("id", id), slog.Any("err", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return sqlc.Swosh{}, false
	case expired:
		// Expired, but the expiry job has not deleted it yet.
	default:
		s.touch(r, sw.ID)
		return sw, true
	}
	s.renderStatus(w, r, http.StatusNotFound, "notfound.html", nil)
	return sqlc.Swosh{}, false
}

// previewBot matches the User-Agent of the bots that chat apps and social
// networks send to preview a link someone has posted. iMessage pretends to be
// Facebook's and Twitter's, and Signal WhatsApp's. Slack fetches the page as
// Slackbot, but the QR code also as Slack-ImgProxy and from its Android app
// (slack/26.12). It names each bot, since some phones have "bot" in their name
// (Cubot).
var previewBot = regexp.MustCompile(`(?i)^WhatsApp/|^Slack|facebookexternalhit|Twitterbot|Discordbot|TelegramBot|LinkedInBot|SkypeUriPreview`)

// touch sets the link's last access time, unless a logged-in admin or a link
// preview bot made the request. A failure is logged but doesn't stop the link
// from being served.
func (s *server) touch(r *http.Request, id string) {
	if previewBot.MatchString(r.UserAgent()) {
		return
	}
	if p := s.currentUser(r); p != nil && p.has(auth.RoleAdmin) {
		return
	}
	if err := s.Store.TouchSwosh(r.Context(), sqlc.TouchSwoshParams{ID: id, Now: s.now()}); err != nil {
		slog.ErrorContext(r.Context(), "record link access", slog.String("id", id), slog.Any("err", err))
	}
}

// editable lists the fields of sw that the payer may change in Swish, e.g.
// "the amount and the message".
func editable(sw sqlc.Swosh, l lang) string {
	var fields []string
	for _, f := range []struct {
		on  bool
		key string
	}{
		{sw.PayeeEditable, "editable.number"},
		{sw.AmountEditable, "editable.amount"},
		{sw.MessageEditable, "editable.message"},
	} {
		if f.on {
			fields = append(fields, mustTr(l, f.key))
		}
	}
	switch len(fields) {
	case 0:
		return ""
	case 1:
		return fields[0]
	default:
		return strings.Join(fields[:len(fields)-1], ", ") + " " + mustTr(l, "editable.and") + " " + fields[len(fields)-1]
	}
}

func payment(sw sqlc.Swosh) swish.Payment {
	p := swish.Payment{
		Payee:           sw.Payee,
		Amount:          sw.Amount,
		PayeeEditable:   sw.PayeeEditable,
		AmountEditable:  sw.AmountEditable,
		MessageEditable: sw.MessageEditable,
	}
	if sw.Description != nil {
		p.Message = *sw.Description
	}
	return p
}

type createResponse struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

type errorResponse struct {
	Error  bool   `json:"error"`
	Reason string `json:"reason"`
	// Field is the request field the error is about, if it is about one.
	Field string `json:"field,omitempty"`
}

func (s *server) create(w http.ResponseWriter, r *http.Request) {
	l := requestLang(r)
	var req createRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodySize)).Decode(&req); err != nil {
		s.createFailed(w, http.StatusBadRequest, errorResponse{Reason: mustTr(l, "api.badinput")})
		return
	}
	n, err := req.validate(s.now())
	var verr validationError
	switch {
	case errors.As(err, &verr):
		s.createFailed(w, http.StatusBadRequest, errorResponse{Reason: verr.in(l), Field: verr.field})
		return
	case err != nil:
		s.createFailed(w, http.StatusBadRequest, errorResponse{Reason: err.Error()})
		return
	}
	sw, err := s.insert(r.Context(), l, n)
	if err != nil {
		slog.ErrorContext(r.Context(), "create link", slog.Any("err", err))
		s.createFailed(w, http.StatusInternalServerError, errorResponse{Reason: mustTr(l, "api.failed")})
		return
	}
	s.Metrics.CreateSuccess.Inc()
	slog.InfoContext(r.Context(), "created link", slog.Any("link", sw))
	writeJSON(w, http.StatusOK, createResponse{ID: sw.ID, URL: s.baseURL() + "/" + sw.ID})
}

// newID returns a random link id with words in l. It is two words, or three for
// a link that lasts forever: those keep their ids taken, so they would use up
// the two-word ones, and they are around longer for someone to guess.
func newID(l lang, forever bool) string {
	adjectives := 1
	if forever {
		adjectives = 2
	}
	if l == english {
		return linkid.English(adjectives)
	}
	return linkid.Swedish(adjectives)
}

// insert stores n under a new random id in l, retrying if the id is taken.
func (s *server) insert(ctx context.Context, l lang, n newSwosh) (sqlc.Swosh, error) {
	var err error
	for range createAttempts {
		var sw sqlc.Swosh
		sw, err = s.Store.CreateSwosh(ctx, sqlc.CreateSwoshParams{
			ID:              s.newID(l, n.ExpiresOn == nil),
			Payee:           n.Payee,
			Amount:          n.Amount,
			Description:     n.Description,
			ExpiresOn:       n.ExpiresOn,
			PayeeEditable:   n.PayeeEditable,
			AmountEditable:  n.AmountEditable,
			MessageEditable: n.MessageEditable,
		})
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23505" { // unique_violation
			return sw, err
		}
	}
	return sqlc.Swosh{}, err
}

func (s *server) createFailed(w http.ResponseWriter, code int, resp errorResponse) {
	s.Metrics.CreateFailed.Inc()
	resp.Error = true
	varyLang(w)
	writeJSON(w, code, resp)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *server) serverError(w http.ResponseWriter, r *http.Request, what string, err error) {
	slog.ErrorContext(r.Context(), what, slog.Any("err", err))
	http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
}

func (s *server) render(w http.ResponseWriter, r *http.Request, name string, data any) {
	s.renderStatus(w, r, http.StatusOK, name, data)
}

func (s *server) renderStatus(w http.ResponseWriter, r *http.Request, code int, name string, data any) {
	var buf bytes.Buffer
	if err := s.tmpl[look{requestLang(r), requestTheme(r)}].ExecuteTemplate(&buf, name, data); err != nil {
		slog.ErrorContext(r.Context(), "render template", slog.String("template", name), slog.Any("err", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	varyLang(w)
	w.WriteHeader(code)
	_, _ = buf.WriteTo(w)
}

// instrument records request durations, labelled by route pattern the way
// Micrometer labels them by URI template.
func (s *server) instrument(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)

		// The mux sets r.Pattern on the request it was given.
		uri := "NOT_FOUND"
		if r.Pattern != "" {
			_, uri, _ = strings.Cut(r.Pattern, " ")
			uri = strings.TrimSuffix(uri, "{$}")
		}
		s.Metrics.HTTPRequests.
			WithLabelValues(r.Method, uri, strconv.Itoa(rec.status)).
			Observe(time.Since(start).Seconds())
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
