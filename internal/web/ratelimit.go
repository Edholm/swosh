package web

import (
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
)

const (
	// missBurst is how many unknown links a client may open in a row. It is
	// generous because everyone behind a mobile operator's or a company's NAT
	// counts as one client.
	missBurst = 60
	// missRefill is how often a client may open one more after that.
	missRefill = time.Minute
	// missClients bounds the memory used. The client seen longest ago is
	// forgotten first.
	missClients = 10_000
)

// missLimiter stops clients from finding links by trying ids, which are only
// two words for links that expire. Each client has a bucket of tokens, and
// opening an unknown link costs one. Links that exist are free.
type missLimiter struct {
	mu      sync.Mutex
	buckets *lru.Cache[netip.Prefix, *bucket]
}

type bucket struct {
	tokens  float64
	updated time.Time
}

func newMissLimiter() *missLimiter {
	c, _ := lru.New[netip.Prefix, *bucket](missClients) // only fails for a size below 1
	return &missLimiter{buckets: c}
}

// take spends a token of client and reports whether it had one. It must be
// called before the lookup, or many requests at once would all get through.
// Call refund if the link turns out to exist.
func (m *missLimiter) take(client netip.Prefix, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.buckets.Get(client)
	if !ok {
		b = &bucket{tokens: missBurst, updated: now}
		m.buckets.Add(client, b)
	}
	if d := now.Sub(b.updated); d > 0 {
		b.tokens = min(missBurst, b.tokens+d.Seconds()/missRefill.Seconds())
		b.updated = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// refund gives back a token that take spent.
func (m *missLimiter) refund(client netip.Prefix) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if b, ok := m.buckets.Get(client); ok {
		b.tokens = min(missBurst, b.tokens+1)
	}
}

// clientNet is the network r came from: a single IPv4 address, or an IPv6
// /56, since one customer gets many addresses. It is false when the client
// can't be told apart from others.
//
// A peer with a private address is taken to be the reverse proxy, and the
// last address in X-Forwarded-For, the one that proxy added, to be the client.
// Clients that still have a private address are on the local network, or
// hidden behind Docker's. Limiting those could lock everyone out at once.
func clientNet(r *http.Request) (netip.Prefix, bool) {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Prefix{}, false
	}
	addr := peer.Addr().Unmap()
	if isLocal(addr) {
		hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
		addr, err = netip.ParseAddr(strings.TrimSpace(hops[len(hops)-1]))
		if err != nil {
			return netip.Prefix{}, false
		}
		addr = addr.Unmap()
		if isLocal(addr) {
			return netip.Prefix{}, false
		}
	}
	bits := 32
	if addr.Is6() {
		bits = 56
	}
	p, err := addr.WithZone("").Prefix(bits)
	return p, err == nil
}

func isLocal(a netip.Addr) bool {
	return a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast()
}
