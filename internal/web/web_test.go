package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/Edholm/swosh/internal/db"
	"github.com/Edholm/swosh/internal/db/dbtest"
	"github.com/Edholm/swosh/internal/db/sqlc"
	"github.com/Edholm/swosh/internal/logtest"
	"github.com/Edholm/swosh/internal/metrics"
	"github.com/Edholm/swosh/internal/swish"
)

var now = time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)

// fakeStore keeps links in memory. CreateSwosh fails with a unique violation
// for ids that are taken, like Postgres.
type fakeStore struct {
	links   map[string]sqlc.Swosh
	users   map[string]sqlc.User
	created []sqlc.CreateSwoshParams
	touched []sqlc.TouchSwoshParams
	err     error
	// touchErr fails TouchSwosh only.
	touchErr error
}

func (f *fakeStore) TouchSwosh(_ context.Context, arg sqlc.TouchSwoshParams) error {
	if f.touchErr != nil {
		return f.touchErr
	}
	f.touched = append(f.touched, arg)
	if sw, ok := f.links[arg.ID]; ok {
		sw.LastAccessedAt = &arg.Now
		f.links[arg.ID] = sw
	}
	return nil
}

func (f *fakeStore) GetSwosh(_ context.Context, id string) (sqlc.Swosh, error) {
	if f.err != nil {
		return sqlc.Swosh{}, f.err
	}
	sw, ok := f.links[id]
	if !ok {
		return sqlc.Swosh{}, pgx.ErrNoRows
	}
	return sw, nil
}

func (f *fakeStore) CreateSwosh(_ context.Context, arg sqlc.CreateSwoshParams) (sqlc.Swosh, error) {
	if f.err != nil {
		return sqlc.Swosh{}, f.err
	}
	f.created = append(f.created, arg)
	if _, ok := f.links[arg.ID]; ok {
		return sqlc.Swosh{}, &pgconn.PgError{Code: "23505"}
	}
	sw := sqlc.Swosh{
		ID: arg.ID, Payee: arg.Payee, Amount: arg.Amount,
		Description: arg.Description, ExpiresOn: arg.ExpiresOn, CreatedAt: now,
		PayeeEditable: arg.PayeeEditable, AmountEditable: arg.AmountEditable, MessageEditable: arg.MessageEditable,
	}
	f.links[arg.ID] = sw
	return sw, nil
}

type fakeQR struct {
	got swish.Payment
	err error
}

func (f *fakeQR) PNG(_ context.Context, p swish.Payment) ([]byte, error) {
	f.got = p
	return []byte("png"), f.err
}

type testServer struct {
	*server
	store   *fakeStore
	qr      *fakeQR
	handler http.Handler
}

func newTestServer(t *testing.T, links ...sqlc.Swosh) *testServer {
	t.Helper()
	store := &fakeStore{links: map[string]sqlc.Swosh{}, users: map[string]sqlc.User{}}
	for _, l := range links {
		store.links[l.ID] = l
	}
	qr := &fakeQR{}
	s := newServer(Config{
		Store:    store,
		QR:       qr,
		Metrics:  metrics.New(metrics.Labels{}),
		Scheme:   "https",
		Hostname: "test.swosh.me",
	})
	s.now = func() time.Time { return now }
	return &testServer{server: s, store: store, qr: qr, handler: s.routes()}
}

// do sends a request with English picked, which most tests check the texts in.
func (ts *testServer) do(t *testing.T, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req := httptest.NewRequestWithContext(t.Context(), method, target, r)
	req.AddCookie(&http.Cookie{Name: langCookie, Value: string(english)})
	rec := httptest.NewRecorder()
	ts.handler.ServeHTTP(rec, req)
	return rec
}

func ptr[T any](v T) *T { return &v }

// captureLogs sends the logs to a buffer. The function it returns gives the
// fields of the first record with msg, as JSON.
func (ts *testServer) captureLogs(t *testing.T) func(msg string) map[string]json.RawMessage {
	t.Helper()
	buf := logtest.Capture(t)
	return func(msg string) map[string]json.RawMessage {
		t.Helper()
		for line := range bytes.Lines(buf.Bytes()) {
			var rec map[string]json.RawMessage
			if err := json.Unmarshal(line, &rec); err != nil {
				t.Fatalf("decode log %q: %v", line, err)
			}
			if string(rec["msg"]) == strconv.Quote(msg) {
				return rec
			}
		}
		t.Fatalf("no %q record in the log:\n%s", msg, buf.String())
		return nil
	}
}

// wantLogged checks the fields of a log record, given as JSON.
func wantLogged(t *testing.T, rec map[string]json.RawMessage, fields map[string]string) {
	t.Helper()
	for k, want := range fields {
		if got := string(rec[k]); got != want {
			t.Errorf("logged %s = %s, want %s", k, got, want)
		}
	}
}

func TestNotFoundWhenLinkIsMissing(t *testing.T) {
	expired := sqlc.Swosh{ID: "old123", Payee: "1230000000", Amount: 1, ExpiresOn: ptr(now.Add(-time.Second))}
	ts := newTestServer(t, expired)
	for _, target := range []string{"/asdfg", "/asdfg/redir", "/asdfg/qr", "/old123", "/old123/redir"} {
		t.Run(target, func(t *testing.T) {
			rec := ts.do(t, http.MethodGet, target, "")
			if rec.Code != http.StatusNotFound {
				t.Errorf("status = %d, want %d", rec.Code, http.StatusNotFound)
			}
			if loc := rec.Header().Get("Location"); loc != "" {
				t.Errorf("Location = %q, want none", loc)
			}
			if !strings.Contains(rec.Body.String(), "Link not found") {
				t.Errorf("body = %q, want the not found page", rec.Body)
			}
		})
	}
}

func TestAccessIsRecorded(t *testing.T) {
	for _, target := range []string{"/abc123", "/abc123/redir", "/abc123/qr"} {
		t.Run(target, func(t *testing.T) {
			ts := newTestServer(t, sqlc.Swosh{ID: "abc123", Payee: "1230000000", Amount: 1})
			ts.do(t, http.MethodGet, target, "")
			want := []sqlc.TouchSwoshParams{{ID: "abc123", Now: now}}
			if !slices.Equal(ts.store.touched, want) {
				t.Errorf("touched = %v, want %v", ts.store.touched, want)
			}
		})
	}
}

func TestAccessIsNotRecordedForMissingLinks(t *testing.T) {
	expired := sqlc.Swosh{ID: "old123", Payee: "1230000000", Amount: 1, ExpiresOn: ptr(now.Add(-time.Second))}
	ts := newTestServer(t, expired)
	ts.do(t, http.MethodGet, "/old123", "")
	ts.do(t, http.MethodGet, "/nope12", "")
	if len(ts.store.touched) != 0 {
		t.Errorf("touched = %v, want none", ts.store.touched)
	}
}

func TestAccessByPreviewBotsIsNotRecorded(t *testing.T) {
	for _, tt := range []struct {
		name, userAgent string
		recorded        bool
	}{
		{"Slack", "Slackbot-LinkExpanding 1.0 (+https://api.slack.com/robots)", false},
		{"Slack image proxy", "Slack-ImgProxy (+https://api.slack.com/robots)", false},
		{"Slack Android app", "slack/26.12.30.0.90016512 (Google Pixel 9 Pro; Android 17; store com.android.vending)", false},
		{"iMessage", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_11_1) AppleWebKit/601.2.4 (KHTML, like Gecko) Version/9.0.1 Safari/601.2.4 facebookexternalhit/1.1 Facebot Twitterbot/1.0", false},
		{"WhatsApp", "WhatsApp/2.23.20.0", false},
		{"Discord", "Mozilla/5.0 (compatible; Discordbot/2.0; +https://discordapp.com)", false},
		{"Telegram", "TelegramBot (like TwitterBot)", false},
		{"LinkedIn", "LinkedInBot/1.0 (compatible; Mozilla/5.0; Apache-HttpClient +http://www.linkedin.com)", false},
		{"Teams", "Mozilla/5.0 (Windows NT 6.1; WOW64) SkypeUriPreview Preview/0.5", false},
		{"browser", "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Mobile/15E148 Safari/604.1", true},
		{"Cubot phone", "Mozilla/5.0 (Linux; Android 11; CUBOT NOTE 20) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Mobile Safari/537.36", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ts := newTestServer(t, sqlc.Swosh{ID: "abc123", Payee: "1230000000", Amount: 1})
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/abc123", nil)
			req.Header.Set("User-Agent", tt.userAgent)
			rec := httptest.NewRecorder()
			ts.handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
			}
			if got := len(ts.store.touched) != 0; got != tt.recorded {
				t.Errorf("recorded = %t, want %t", got, tt.recorded)
			}
		})
	}
}

func TestFailedAccessRecordStillServesLink(t *testing.T) {
	ts := newTestServer(t, sqlc.Swosh{ID: "abc123", Payee: "1230000000", Amount: 1})
	logged := ts.captureLogs(t)
	ts.store.touchErr = errors.New("connection refused")
	if rec := ts.do(t, http.MethodGet, "/abc123", ""); rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", rec.Code)
	}
	wantLogged(t, logged("record link access"), map[string]string{"id": `"abc123"`, "err": `"connection refused"`})
}

func TestDatabaseErrorIsNotARedirect(t *testing.T) {
	ts := newTestServer(t)
	ts.store.err = errors.New("connection refused")
	if rec := ts.do(t, http.MethodGet, "/asdfg", ""); rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
}

func TestRedirectToSwish(t *testing.T) {
	ts := newTestServer(t, sqlc.Swosh{ID: "asdf123", Payee: "070-000 00 00", Amount: 100, Description: ptr("msg"), AmountEditable: true, MessageEditable: true})
	rec := ts.do(t, http.MethodGet, "/asdf123/redir", "")
	if rec.Code != http.StatusTemporaryRedirect {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusTemporaryRedirect)
	}
	want := swish.Payment{Payee: "070-000 00 00", Amount: 100, Message: "msg", AmountEditable: true, MessageEditable: true}.URI()
	if loc := rec.Header().Get("Location"); loc != want {
		t.Errorf("Location = %q, want %q", loc, want)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("body = %q, want empty", rec.Body)
	}
}

func TestPreview(t *testing.T) {
	ts := newTestServer(t,
		sqlc.Swosh{ID: "abc123", Payee: "070-000 00 00", Amount: 100, Description: ptr("<b>pizza</b>"), ExpiresOn: ptr(now.Add(time.Hour))},
		sqlc.Swosh{ID: "forevr", Payee: "1230000000", Amount: 5, PayeeEditable: true, AmountEditable: true, MessageEditable: true},
	)

	rec := ts.do(t, http.MethodGet, "/abc123", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`<meta property="og:title" content="Swish 100kr to 070-000 00 00"/>`,
		`<meta property="og:image" content="https://test.swosh.me/abc123/qr">`,
		`<dd>&lt;b&gt;pizza&lt;/b&gt;</dd>`,
		`<time datetime="2026-10-22T13:00:00Z">`,
		`href="swish://payment?data=%7B%22version%22%3A1%2C`,
		`src="/abc123/qr"`,
		`data-url="https://test.swosh.me/abc123"`,
		`in Swish.</p>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("preview is missing %s", want)
		}
	}

	body = ts.do(t, http.MethodGet, "/forevr", "").Body.String()
	for _, want := range []string{`content="No message given..."`, `<dd>Never</dd>`, `where you can change the number, the amount and the message.`} {
		if !strings.Contains(body, want) {
			t.Errorf("preview of a link without message and expiry is missing %s", want)
		}
	}
	if strings.Contains(body, "<dt>Message</dt>") {
		t.Error("preview of a link without message shows a description")
	}
}

func TestQR(t *testing.T) {
	ts := newTestServer(t, sqlc.Swosh{ID: "abc123", Payee: "070-000 00 00", Amount: 100})
	rec := ts.do(t, http.MethodGet, "/abc123/qr", "")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" || rec.Body.String() != "png" {
		t.Errorf("got %d %q %q, want a PNG", rec.Code, rec.Header().Get("Content-Type"), rec.Body)
	}
	if want := (swish.Payment{Payee: "070-000 00 00", Amount: 100}); ts.qr.got != want {
		t.Errorf("QR for %+v, want %+v", ts.qr.got, want)
	}

	ts.qr.err = errors.New("swish is down")
	if rec := ts.do(t, http.MethodGet, "/abc123/qr", ""); rec.Code != http.StatusBadGateway {
		t.Errorf("status with Swish down = %d, want %d", rec.Code, http.StatusBadGateway)
	}
}

func TestIndexAndStaticFiles(t *testing.T) {
	ts := newTestServer(t)
	for _, target := range []string{"/", "/css/swosh.css", "/js/swosh.js", "/js/preview.js", "/js/copy.js", "/js/time.js", "/img/icon.svg", "/img/icons.svg", "/img/og.png", "/font/familjen-grotesk.woff2"} {
		if rec := ts.do(t, http.MethodGet, target, ""); rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", target, rec.Code)
		}
	}
	index := ts.do(t, http.MethodGet, "/", "").Body.String()
	for _, want := range []string{`<meta property="og:image" content="https://test.swosh.me/img/og.png">`, `data-max="150000"`, `data-message-required="15768000"`} {
		if !strings.Contains(index, want) {
			t.Errorf("index is missing %s", want)
		}
	}
}

func TestCreateErrors(t *testing.T) {
	long := strings.Repeat("a", 51)
	const needMessage = "A message is required for links that expire after 6 months or more, or never"
	tests := []struct {
		name, body, reason, field string
	}{
		{"invalid body", `{"version":1,"payee":{"value":"herp"},"amount":{"value":1},"message":{"value":"derp"}}`, "Invalid input format!", ""},
		{"not JSON", `phone=0700000000`, "Invalid input format!", ""},
		{"amount not a number", `{"phone":"0700000000","amount":"lots"}`, "Invalid input format!", ""},
		{"amount over the Swish limit", `{"phone":"0700000000","amount":150001}`, "Maximum allowed amount is 150000. Got 150001", "amount"},
		{"amount over int32", `{"phone":"0700000000","amount":2147483648}`, "Maximum allowed amount is 150000. Got 2147483648", "amount"},
		{"amount over int64", `{"phone":"0700000000","amount":"` + strings.Repeat("9", 30) + `"}`, "Invalid input format!", ""},
		// The body is cut off at maxBodySize, so the decoder never sees all of it.
		{"huge amount", `{"phone":"0700000000","amount":"` + strings.Repeat("9", 1<<20) + `"}`, "Invalid input format!", ""},
		{"missing amount", `{"phone":"0700000000","message":"msg","expireAfterSeconds":100}`, "Missing input parameters. 'phone' and 'amount' is required", ""},
		{"empty amount from the form", `{"phone":"0700000000","amount":""}`, "Missing input parameters. 'phone' and 'amount' is required", ""},
		{"missing phone", `{"amount":100,"message":"msg","expireAfterSeconds":100}`, "Missing input parameters. 'phone' and 'amount' is required", ""},
		{"blank phone", `{"phone":"          ","amount":100,"message":"msg"}`, "Missing input parameters. 'phone' and 'amount' is required", ""},
		{"zero amount", `{"phone":"0700000000","amount":0,"message":"msg"}`, "Minimum allowed amount is 1. Got 0", "amount"},
		{"negative amount", `{"phone":"0700000000","amount":-1,"message":"msg"}`, "Minimum allowed amount is 1. Got -1", "amount"},
		{"too long description", `{"phone":"0700000000","amount":100,"message":"` + long + `"}`, "Description is too long. Max 50 chars. Got 51", "message"},
		{"invalid phone number", `{"phone":"070000000a","amount":100,"message":"msg"}`, "'070000000a' is not a mobile number", "phone"},
		{"unparsable phone number", `{"phone":"x","amount":100}`, "'x' is not a valid phone number", "phone"},
		{"landline", `{"phone":"08-123 456","amount":100}`, "'08-123 456' is not a mobile number", "phone"},
		{"foreign mobile", `{"phone":"+4791234567","amount":100}`, "'+4791234567' is not a mobile number", "phone"},
		{"no message for 6 months", `{"phone":"0700000000","amount":100,"expireAfterSeconds":15768000}`, needMessage, "message"},
		{"blank message for 6 months", `{"phone":"0700000000","amount":100,"message":"  ","expireAfterSeconds":"15768000"}`, needMessage, "message"},
		{"no message for a year", `{"phone":"0700000000","amount":100,"expireAfterSeconds":31536000}`, needMessage, "message"},
		{"no message, never expires", `{"phone":"0700000000","amount":100,"expireAfterSeconds":null}`, needMessage, "message"},
		{"no message, never expires from the form", `{"phone":"1230000000","amount":"25","message":"","expireAfterSeconds":""}`, needMessage, "message"},
		{"negative expiry", `{"phone":"0700000000","amount":100,"expireAfterSeconds":-1}`, "'expireAfterSeconds' must be between 0 and 3153600000. Got -1", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := newTestServer(t)
			rec := ts.do(t, http.MethodPost, "/api/create", tt.body)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", rec.Code)
			}
			var got errorResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode %q: %v", rec.Body, err)
			}
			if want := (errorResponse{Error: true, Reason: tt.reason, Field: tt.field}); got != want {
				t.Errorf("response = %+v, want %+v", got, want)
			}
			if len(ts.store.created) != 0 {
				t.Errorf("stored %+v, want nothing", ts.store.created)
			}
			if n := testutil.ToFloat64(ts.Metrics.CreateFailed); n != 1 {
				t.Errorf("create_failed_total = %v, want 1", n)
			}
		})
	}
}

func TestCreate(t *testing.T) {
	tests := []struct {
		name string
		body string
		want sqlc.CreateSwoshParams
	}{
		{
			name: "max length description",
			body: `{"phone":"0700000000","amount":100,"message":"` + strings.Repeat("b", 50) + `","expireAfterSeconds":100}`,
			want: sqlc.CreateSwoshParams{Payee: "070-000 00 00", Amount: 100, Description: ptr(strings.Repeat("b", 50)), ExpiresOn: ptr(now.Add(100 * time.Second)), MessageEditable: true},
		},
		{
			name: "multi-byte description counted in characters",
			body: `{"phone":"0700000000","amount":100,"message":"` + strings.Repeat("ö", 50) + `"}`,
			want: sqlc.CreateSwoshParams{Payee: "070-000 00 00", Amount: 100, Description: ptr(strings.Repeat("ö", 50)), ExpiresOn: ptr(now.Add(defaultExpiry)), MessageEditable: true},
		},
		{
			name: "largest amount Swish allows",
			body: `{"phone":"0700000000","amount":150000}`,
			want: sqlc.CreateSwoshParams{Payee: "070-000 00 00", Amount: 150000, ExpiresOn: ptr(now.Add(defaultExpiry)), MessageEditable: true},
		},
		{
			name: "missing message",
			body: `{"phone":"0700000000","amount":100,"expireAfterSeconds":100}`,
			want: sqlc.CreateSwoshParams{Payee: "070-000 00 00", Amount: 100, ExpiresOn: ptr(now.Add(100 * time.Second)), MessageEditable: true},
		},
		{
			name: "blank message",
			body: `{"phone":"0700000000","amount":100,"message":"   "}`,
			want: sqlc.CreateSwoshParams{Payee: "070-000 00 00", Amount: 100, ExpiresOn: ptr(now.Add(defaultExpiry)), MessageEditable: true},
		},
		{
			name: "missing expiry gets the default",
			body: `{"phone":"0700000000","amount":100,"message":"msg"}`,
			want: sqlc.CreateSwoshParams{Payee: "070-000 00 00", Amount: 100, Description: ptr("msg"), ExpiresOn: ptr(now.Add(defaultExpiry)), MessageEditable: true},
		},
		{
			name: "null expiry never expires",
			body: `{"phone":"0700000000","amount":100,"message":"msg","expireAfterSeconds":null}`,
			want: sqlc.CreateSwoshParams{Payee: "070-000 00 00", Amount: 100, Description: ptr("msg"), MessageEditable: true},
		},
		{
			name: "zero expiry never expires",
			body: `{"phone":" 070-000 00 00 ","amount":100,"message":"msg","expireAfterSeconds":0}`,
			want: sqlc.CreateSwoshParams{Payee: "070-000 00 00", Amount: 100, Description: ptr("msg"), MessageEditable: true},
		},
		{
			// The web form sends every value as a string, and "" for "Never".
			name: "form values as strings",
			body: `{"phone":"1230000000","amount":"25","message":"msg","expireAfterSeconds":""}`,
			want: sqlc.CreateSwoshParams{Payee: "1230000000", Amount: 25, Description: ptr("msg"), MessageEditable: true},
		},
		{
			name: "no message just under 6 months",
			body: `{"phone":"0700000000","amount":100,"expireAfterSeconds":15767999}`,
			want: sqlc.CreateSwoshParams{Payee: "070-000 00 00", Amount: 100, ExpiresOn: ptr(now.Add(15767999 * time.Second)), MessageEditable: true},
		},
		{
			name: "message for 6 months",
			body: `{"phone":"0700000000","amount":100,"message":"Hyra","expireAfterSeconds":15768000}`,
			want: sqlc.CreateSwoshParams{Payee: "070-000 00 00", Amount: 100, Description: ptr("Hyra"), ExpiresOn: ptr(now.Add(longExpiry)), MessageEditable: true},
		},
		{
			name: "form values with expiry",
			body: `{"phone":"0701234567","amount":"25","message":"","expireAfterSeconds":"3600"}`,
			want: sqlc.CreateSwoshParams{Payee: "070-123 45 67", Amount: 25, ExpiresOn: ptr(now.Add(time.Hour)), MessageEditable: true},
		},
		{
			name: "editable fields",
			body: `{"phone":"0700000000","amount":100,"payeeEditable":true,"amountEditable":true,"messageEditable":false}`,
			want: sqlc.CreateSwoshParams{Payee: "070-000 00 00", Amount: 100, ExpiresOn: ptr(now.Add(defaultExpiry)), PayeeEditable: true, AmountEditable: true},
		},
		{
			name: "null editable flags get the defaults",
			body: `{"phone":"0700000000","amount":100,"payeeEditable":null,"amountEditable":null,"messageEditable":null}`,
			want: sqlc.CreateSwoshParams{Payee: "070-000 00 00", Amount: 100, ExpiresOn: ptr(now.Add(defaultExpiry)), MessageEditable: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := newTestServer(t)
			ts.newID = func(lang, bool) string { return "edaeda" }
			rec := ts.do(t, http.MethodPost, "/api/create", tt.body)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d (%s), want 200", rec.Code, rec.Body)
			}
			var got createResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode %q: %v", rec.Body, err)
			}
			if want := (createResponse{ID: "edaeda", URL: "https://test.swosh.me/edaeda"}); got != want {
				t.Errorf("response = %+v, want %+v", got, want)
			}
			if len(ts.store.created) != 1 {
				t.Fatalf("stored %d links, want 1", len(ts.store.created))
			}
			tt.want.ID = "edaeda"
			assertParams(t, ts.store.created[0], tt.want)
			if n := testutil.ToFloat64(ts.Metrics.CreateSuccess); n != 1 {
				t.Errorf("create_success_total = %v, want 1", n)
			}
		})
	}
}

func TestCreateAcceptsValidPhoneNumbers(t *testing.T) {
	for _, phone := range []string{"072-000 00 00", "0730 00 00 00", "+46760000000", "0790000000", "070 000 00 00", "1230000000"} {
		t.Run(phone, func(t *testing.T) {
			ts := newTestServer(t)
			rec := ts.do(t, http.MethodPost, "/api/create", `{"phone":"`+phone+`","amount":100,"message":"msg","expireAfterSeconds":100}`)
			if rec.Code != http.StatusOK {
				t.Errorf("status = %d (%s), want 200", rec.Code, rec.Body)
			}
		})
	}
}

func TestCreateRetriesTakenIDs(t *testing.T) {
	ts := newTestServer(t, sqlc.Swosh{ID: "taken1"})
	ids := []string{"taken1", "free11"}
	ts.newID = func(lang, bool) string {
		id := ids[0]
		ids = ids[1:]
		return id
	}
	rec := ts.do(t, http.MethodPost, "/api/create", `{"phone":"0700000000","amount":1}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"id":"free11"`) {
		t.Errorf("got %d %s, want 200 with id free11", rec.Code, rec.Body)
	}
}

// TestCreateUsesPageLanguage checks that the words in the id are in the
// language of the page the link was made on.
func TestCreateUsesPageLanguage(t *testing.T) {
	for _, tt := range []struct {
		name, cookie string
		want         lang
	}{
		{"English", "en", english},
		{"Swedish", "sv", swedish},
		{"no cookie", "", swedish},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ts := newTestServer(t)
			ts.newID = func(l lang, _ bool) string { return "id-" + string(l) }
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/create", strings.NewReader(`{"phone":"0700000000","amount":1}`))
			if tt.cookie != "" {
				req.AddCookie(&http.Cookie{Name: langCookie, Value: tt.cookie})
			}
			rec := httptest.NewRecorder()
			ts.handler.ServeHTTP(rec, req)
			if want := `"id":"id-` + string(tt.want) + `"`; !strings.Contains(rec.Body.String(), want) {
				t.Errorf("got %d %s, want %s", rec.Code, rec.Body, want)
			}
		})
	}
}

// TestCreateIDLength checks that only links that never expire get a third word.
func TestCreateIDLength(t *testing.T) {
	for _, tt := range []struct {
		name, expiry string // expiry is JSON to add to the request
		words        int
	}{
		{"default expiry", "", 2},
		{"an hour", `,"expireAfterSeconds":3600`, 2},
		{"a year", `,"expireAfterSeconds":31536000`, 2},
		{"null never expires", `,"expireAfterSeconds":null`, 3},
		{"0 never expires", `,"expireAfterSeconds":0`, 3},
	} {
		for _, l := range []lang{english, swedish} {
			t.Run(tt.name+" "+string(l), func(t *testing.T) {
				ts := newTestServer(t)
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/create",
					strings.NewReader(`{"phone":"0700000000","amount":1,"message":"msg"`+tt.expiry+`}`))
				req.AddCookie(&http.Cookie{Name: langCookie, Value: string(l)})
				rec := httptest.NewRecorder()
				ts.handler.ServeHTTP(rec, req)
				var got createResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK {
					t.Fatalf("create: %d %s", rec.Code, rec.Body)
				}
				if n := len(strings.Split(got.ID, "-")); n != tt.words {
					t.Errorf("id %q has %d words, want %d", got.ID, n, tt.words)
				}
			})
		}
	}
}

func TestCreateDatabaseError(t *testing.T) {
	ts := newTestServer(t)
	ts.store.err = errors.New("connection refused")
	rec := ts.do(t, http.MethodPost, "/api/create", `{"phone":"0700000000","amount":1}`)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "Unable to generate Swosh!") {
		t.Errorf("got %d %s, want 500 with a reason", rec.Code, rec.Body)
	}
}

func TestCreateIsLogged(t *testing.T) {
	ts := newTestServer(t)
	logged := ts.captureLogs(t)
	ts.newID = func(lang, bool) string { return "brave-otter" }
	ts.do(t, http.MethodPost, "/api/create", `{"phone":"0700000000","amount":100,"message":"Fika","expireAfterSeconds":3600}`)
	wantLogged(t, logged("created link"), map[string]string{
		// Anyone can create links, so their phone numbers and messages stay out of the log.
		"link": `{"id":"brave-otter","amount":100,"expires_on":"2026-10-22T13:00:00Z"}`,
	})
}

func TestRequestMetrics(t *testing.T) {
	ts := newTestServer(t,
		sqlc.Swosh{ID: "abc123", Payee: "1230000000", Amount: 1},
		sqlc.Swosh{ID: "def456", Payee: "1230000000", Amount: 2},
	)
	ts.do(t, http.MethodGet, "/abc123/redir", "")
	ts.do(t, http.MethodGet, "/def456/redir", "")
	if n := testutil.CollectAndCount(ts.Metrics.HTTPRequests); n != 1 {
		t.Errorf("got %d series, want 1 (both requests share route and status)", n)
	}
	rec := httptest.NewRecorder()
	ts.Metrics.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/prometheus", nil))
	want := `http_server_requests_seconds_count{app="",env="",host="",method="GET",status="307",uri="/{id}/redir"} 2`
	if !strings.Contains(rec.Body.String(), want) {
		t.Errorf("metrics are missing %s", want)
	}
}

// TestCreateAndPreviewWithPostgres runs a link through the real queries.
func TestCreateAndPreviewWithPostgres(t *testing.T) {
	url := dbtest.URL(t)
	if err := db.Migrate(url); err != nil {
		t.Fatal(err)
	}
	pool, err := db.Connect(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	h := New(Config{
		Store:    sqlc.New(pool),
		QR:       &fakeQR{},
		Metrics:  metrics.New(metrics.Labels{}),
		Scheme:   "https",
		Hostname: "test.swosh.me",
	})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/create", strings.NewReader(`{"phone":"0700000000","amount":100,"message":"msg"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var created createResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/"+created.ID, nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "070-000 00 00") {
		t.Errorf("preview: %d, want 200 showing the payee", rec.Code)
	}
}

func assertParams(t *testing.T, got, want sqlc.CreateSwoshParams) {
	t.Helper()
	str := func(p *string) string {
		if p == nil {
			return "<nil>"
		}
		return *p
	}
	tm := func(p *time.Time) string {
		if p == nil {
			return "<nil>"
		}
		return p.String()
	}
	if got.ID != want.ID || got.Payee != want.Payee || got.Amount != want.Amount ||
		str(got.Description) != str(want.Description) || tm(got.ExpiresOn) != tm(want.ExpiresOn) {
		t.Errorf("stored {%s %q %d %q %s}, want {%s %q %d %q %s}",
			got.ID, got.Payee, got.Amount, str(got.Description), tm(got.ExpiresOn),
			want.ID, want.Payee, want.Amount, str(want.Description), tm(want.ExpiresOn))
	}
	if got.PayeeEditable != want.PayeeEditable || got.AmountEditable != want.AmountEditable || got.MessageEditable != want.MessageEditable {
		t.Errorf("stored editable payee/amount/message = %t/%t/%t, want %t/%t/%t",
			got.PayeeEditable, got.AmountEditable, got.MessageEditable,
			want.PayeeEditable, want.AmountEditable, want.MessageEditable)
	}
}
