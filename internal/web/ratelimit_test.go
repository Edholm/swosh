package web

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Edholm/swosh/internal/db/sqlc"
)

func TestClientNet(t *testing.T) {
	tests := []struct {
		name, peer string
		forwarded  []string
		want       string // empty when the client can't be told apart
	}{
		{"direct", "203.0.113.7:1234", nil, "203.0.113.7/32"},
		{"direct, forged header", "203.0.113.7:1234", []string{"198.51.100.1"}, "203.0.113.7/32"},
		{"behind a proxy", "172.18.0.1:1234", []string{"203.0.113.7"}, "203.0.113.7/32"},
		{"behind a proxy, forged header", "172.18.0.1:1234", []string{"198.51.100.1, 203.0.113.7"}, "203.0.113.7/32"},
		{"behind a proxy, forged extra header", "172.18.0.1:1234", []string{"198.51.100.1", "203.0.113.7"}, "203.0.113.7/32"},
		{"behind a proxy on localhost", "[::1]:1234", []string{"203.0.113.7"}, "203.0.113.7/32"},
		{"IPv6", "[2001:db8:1:2ff:3::4]:1234", nil, "2001:db8:1:200::/56"},
		{"IPv4 in IPv6", "[::ffff:203.0.113.7]:1234", nil, "203.0.113.7/32"},
		{"proxy without the header", "172.18.0.1:1234", nil, ""},
		{"bad header", "172.18.0.1:1234", []string{"unknown"}, ""},
		{"local network", "172.18.0.1:1234", []string{"192.168.1.20"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
			r.RemoteAddr = tt.peer
			for _, f := range tt.forwarded {
				r.Header.Add("X-Forwarded-For", f)
			}
			got, ok := clientNet(r)
			if ok != (tt.want != "") || (ok && got.String() != tt.want) {
				t.Errorf("clientNet = %v, %v, want %q", got, ok, tt.want)
			}
		})
	}
}

// TestMissLimiterConcurrent checks that requests sent at once can't share a
// token.
func TestMissLimiterConcurrent(t *testing.T) {
	m := newMissLimiter()
	client := netip.MustParsePrefix("203.0.113.7/32")
	var passed atomic.Int32
	var wg sync.WaitGroup
	for range 10 * missBurst {
		wg.Go(func() {
			if m.take(client, now) {
				passed.Add(1)
			}
		})
	}
	wg.Wait()
	if n := passed.Load(); n != missBurst {
		t.Errorf("%d requests passed, want %d", n, missBurst)
	}
}

func TestUnknownLinksAreLimited(t *testing.T) {
	expired := now.Add(-time.Second)
	ts := newTestServer(t,
		sqlc.Swosh{ID: "modig-utter", Payee: "1230000000", Amount: 1},
		sqlc.Swosh{ID: "gammal-utter", Payee: "1230000000", Amount: 1, ExpiresOn: &expired},
	)
	clock := now
	ts.now = func() time.Time { return clock }
	get := func(client, target string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
		req.RemoteAddr = "172.18.0.1:1234"
		req.Header.Set("X-Forwarded-For", client)
		rec := httptest.NewRecorder()
		ts.handler.ServeHTTP(rec, req)
		return rec
	}
	const guesser, other = "203.0.113.7", "203.0.113.8"

	// Neither links that exist nor paths that can't be links count.
	for range 2 * missBurst {
		wantStatus(t, get(guesser, "/modig-utter"), http.StatusOK)
		wantStatus(t, get(guesser, "/favicon.ico"), http.StatusNotFound)
	}
	wantStatus(t, get(guesser, "/gammal-utter"), http.StatusNotFound)
	for i := range missBurst - 1 {
		wantStatus(t, get(guesser, "/nope"+strconv.Itoa(i)), http.StatusNotFound)
	}

	// Now every link is refused, or the answer would tell which exist.
	for _, target := range []string{"/nope", "/modig-utter", "/modig-utter/redir", "/modig-utter/qr"} {
		rec := get(guesser, target)
		wantStatus(t, rec, http.StatusTooManyRequests)
		if got := rec.Header().Get("Retry-After"); got != "60" {
			t.Errorf("%s: Retry-After = %q, want 60", target, got)
		}
		if !strings.Contains(rec.Body.String(), "<h1>För många försök</h1>") {
			t.Errorf("%s: got %s, want the page about too many attempts", target, rec.Body)
		}
	}
	wantStatus(t, get(guesser, "/"), http.StatusOK)
	wantStatus(t, get(other, "/modig-utter"), http.StatusOK)

	clock = clock.Add(missRefill)
	wantStatus(t, get(guesser, "/modig-utter"), http.StatusOK)
	wantStatus(t, get(guesser, "/nope"), http.StatusNotFound)
	wantStatus(t, get(guesser, "/modig-utter"), http.StatusTooManyRequests)
}

func TestDatabaseErrorsAreNotLimited(t *testing.T) {
	ts := newTestServer(t)
	ts.store.err = http.ErrServerClosed
	for range 2 * missBurst {
		wantStatus(t, ts.do(t, http.MethodGet, "/modig-utter", ""), http.StatusInternalServerError)
	}
}
