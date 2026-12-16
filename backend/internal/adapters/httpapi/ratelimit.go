package httpapi

import (
	"sync"
	"time"
)

// RateLimits bound register and login per process.
//
// This gate is the first layer only. It is process-local, so N API replicas
// allow N times these numbers, and a restart resets it. A shared limiter at
// the HTTPS ingress is required before public access (DUC-38).
//
// Two buckets apply to each register and login attempt, and both must allow:
//
//   - global: every client together, bounded per second with a burst;
//   - peer: one socket peer address (RemoteAddr), bounded per second with a
//     burst. Forwarded headers are not trusted, so a client behind the same
//     proxy as others shares its bucket.
//
// A refused attempt is 429 RATE_LIMITED with Retry-After.
//
// The peer map holds at most MaxPeers entries. When it is full, a peer not
// yet tracked is admitted only if an idle entry (no request for IdleFor) can be
// evicted; otherwise it is refused. No client can make the map grow past
// MaxPeers, and entries it created are reused, so the map is bounded by
// configuration and never by the number of distinct source addresses.
type RateLimits struct {
	GlobalBurst     float64
	GlobalPerSecond float64
	PeerBurst       float64
	PeerPerSecond   float64
	MaxPeers        int
	// IdleFor is how long a peer goes unseen before its entry may be evicted.
	IdleFor time.Duration
}

// DefaultRateLimits sizes the gate for one process with auth.HashSlots
// hashing slots: a login costs one Argon2id pass, so a sustained rate far
// above a few per second only queues work.
func DefaultRateLimits() RateLimits {
	return RateLimits{
		GlobalBurst:     20,
		GlobalPerSecond: 5,
		PeerBurst:       10,
		PeerPerSecond:   0.5,
		MaxPeers:        4096,
		IdleFor:         10 * time.Minute,
	}
}

func (l RateLimits) withDefaults() RateLimits {
	d := DefaultRateLimits()
	if l.GlobalBurst > 0 {
		d.GlobalBurst = l.GlobalBurst
	}
	if l.GlobalPerSecond > 0 {
		d.GlobalPerSecond = l.GlobalPerSecond
	}
	if l.PeerBurst > 0 {
		d.PeerBurst = l.PeerBurst
	}
	if l.PeerPerSecond > 0 {
		d.PeerPerSecond = l.PeerPerSecond
	}
	if l.MaxPeers > 0 {
		d.MaxPeers = l.MaxPeers
	}
	if l.IdleFor > 0 {
		d.IdleFor = l.IdleFor
	}
	return d
}

// bucket is a token bucket of size burst refilling rate tokens per second.
type bucket struct {
	tokens float64
	last   time.Time
}

func (b *bucket) take(now time.Time, burst, rate float64) bool {
	if b.last.IsZero() {
		b.tokens = burst
	} else if elapsed := now.Sub(b.last); elapsed > 0 {
		b.tokens = min(burst, b.tokens+elapsed.Seconds()*rate)
	}
	b.last = now
	if b.tokens >= 1 {
		b.tokens--
		return true
	}
	return false
}

// retryAfter is the time until one token is available.
func (b *bucket) retryAfter(rate float64) time.Duration {
	if b.tokens >= 1 {
		return time.Second
	}
	return max(time.Second, time.Duration((1-b.tokens)/rate*float64(time.Second)))
}

type peerState struct {
	bucket   bucket
	lastSeen time.Time
}

// authGate is safe for concurrent use.
type authGate struct {
	mu     sync.Mutex
	limits RateLimits
	now    func() time.Time
	global bucket
	peers  map[string]*peerState
}

func newAuthGate(limits RateLimits, now func() time.Time) *authGate {
	return &authGate{limits: limits.withDefaults(), now: now, peers: make(map[string]*peerState)}
}

// allow consumes one attempt for peer.
func (g *authGate) allow(peer string) bool {
	now := g.now()
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.global.take(now, g.limits.GlobalBurst, g.limits.GlobalPerSecond) {
		return false
	}
	p := g.peers[peer]
	if p == nil {
		if len(g.peers) >= g.limits.MaxPeers && !g.evictIdleLocked(now) {
			return false
		}
		p = &peerState{}
		g.peers[peer] = p
	}
	p.lastSeen = now
	return p.bucket.take(now, g.limits.PeerBurst, g.limits.PeerPerSecond)
}

// evictIdleLocked removes one entry unseen for IdleFor. It reports false when
// there is none: every tracked peer is active.
func (g *authGate) evictIdleLocked(now time.Time) bool {
	for key, p := range g.peers {
		if now.Sub(p.lastSeen) >= g.limits.IdleFor {
			delete(g.peers, key)
			return true
		}
	}
	return false
}

// retryAfter reports how long a refused peer should wait.
func (g *authGate) retryAfter(peer string) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.global.retryAfter(g.limits.GlobalPerSecond)
}
