package web

import (
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// maxTrackedIPs bounds the limiter map. Each tracked login attempt may
	// occupy two keys (IP+username pair and the IP backstop), so the map holds
	// at most 256 entries total (~128 fully tracked attempts).
	maxTrackedIPs             = 256
	defaultMaxAttempts        = 5
	defaultWindow             = 5 * time.Minute
	defaultLockout            = 15 * time.Minute
	defaultIPLockout          = 2 * time.Minute
	progressiveDelayThreshold = 3
	progressiveDelayDur       = 1500 * time.Millisecond
	maxProgressiveDelay       = 30 * time.Second
)

type attemptState struct {
	count       int
	firstFailed time.Time
	lastFailed  time.Time
	lockedUntil time.Time
	delayUntil  time.Time
}

// LimiterStats is a point-in-time snapshot of the login limiter.
type LimiterStats struct {
	Tracked             int    `json:"tracked"`
	Failures            uint64 `json:"failures"`
	LockedRejections    uint64 `json:"locked_rejections"`
	DelayRejections     uint64 `json:"delay_rejections"`
	SaturatedRejections uint64 `json:"saturated_rejections"`
}

// LoginRateLimiter enforces in-memory brute-force protection for the WebUI.
//
// Two dimensions are tracked (DEC10):
//   - the IP+username pair, with the full 15-minute lockout, so an attacker
//     cannot keep guessing one account;
//   - the IP alone, with a shorter 2-minute backstop, so one address cannot
//     spray many usernames.
//
// The tracked map is strictly bounded (maxTrackedIPs). When full, expired
// entries are pruned and then the least-offending unlocked entry is evicted.
// If every entry is actively locked, new attempts are rejected (fail closed)
// rather than growing the map.
//
// DoS tradeoff (documented per plan B8): fail-closed saturation means an
// attacker who can fill all 256 entries with locked attempts can deny logins
// until the lockouts expire. The shorter IP backstop and the bounded window
// keep that window small, and the saturation counter is exposed in metrics so
// the condition is observable instead of silent.
type LoginRateLimiter struct {
	mu          sync.Mutex
	attempts    map[string]*attemptState
	maxAttempts int
	window      time.Duration
	lockout     time.Duration
	ipLockout   time.Duration
	baseDelay   time.Duration

	failures            atomic.Uint64
	lockedRejections    atomic.Uint64
	delayRejections     atomic.Uint64
	saturatedRejections atomic.Uint64
}

// NewLoginRateLimiter creates a new LoginRateLimiter with bounded memory.
func NewLoginRateLimiter() *LoginRateLimiter {
	return &LoginRateLimiter{
		attempts:    make(map[string]*attemptState),
		maxAttempts: defaultMaxAttempts,
		window:      defaultWindow,
		lockout:     defaultLockout,
		ipLockout:   defaultIPLockout,
		baseDelay:   progressiveDelayDur,
	}
}

// ExtractClientIP extracts the remote IP address, stripping any port number.
// X-Forwarded-For is deliberately ignored: a reverse proxy deployment must be
// configured to pass the real source address (for example, Docker host
// networking or a trusted proxy that rewrites RemoteAddr).
func ExtractClientIP(r *http.Request) string {
	remote := r.RemoteAddr
	host, _, err := net.SplitHostPort(remote)
	if err == nil {
		return host
	}
	return strings.TrimSpace(remote)
}

// clientIPAddr parses the request's source address for ACL checks. IPv6 zone
// suffixes are stripped; an unparsable address returns nil (IsIPAllowed then
// fails closed while access control is enabled).
func clientIPAddr(r *http.Request) net.IP {
	host := ExtractClientIP(r)
	if idx := strings.LastIndexByte(host, '%'); idx >= 0 {
		host = host[:idx]
	}
	return net.ParseIP(host)
}

// normalizeLimiterKey groups IPv4-mapped IPv6 with IPv4 and groups all IPv6
// addresses in the same /64. An attacker with a routed /64 would otherwise get
// 2^64 independent buckets.
func normalizeLimiterKey(ip string) string {
	host := strings.TrimSpace(ip)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if idx := strings.LastIndexByte(host, '%'); idx >= 0 {
		host = host[:idx]
	}

	addr, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	addr = addr.Unmap()
	if addr.Is6() {
		if prefix, err := addr.Prefix(64); err == nil {
			return prefix.String()
		}
	}
	return addr.String()
}

// normalizeUsername folds case and whitespace so an attacker cannot multiply
// buckets by varying the spelling of the same account.
func normalizeUsername(username string) string {
	return strings.ToLower(strings.TrimSpace(username))
}

func accountLimiterKey(ip, username string) string {
	return "acct|" + normalizeLimiterKey(ip) + "|" + normalizeUsername(username)
}

func ipLimiterKey(ip string) string {
	return "ip|" + normalizeLimiterKey(ip)
}

// Check evaluates whether an IP/username pair is locked out and whether the
// time-based progressive delay gate is still active. A non-zero delay is the
// remaining wait before the next credential verification is allowed; once it
// expires Check returns zero so the attempt can proceed (including a correct
// password). The pair lockout takes precedence; the IP backstop is reported
// with its own (shorter) remaining time.
func (l *LoginRateLimiter) Check(ip, username string) (locked bool, remainingLockout time.Duration, delay time.Duration) {
	now := time.Now()

	l.mu.Lock()
	defer l.mu.Unlock()

	for _, key := range []string{accountLimiterKey(ip, username), ipLimiterKey(ip)} {
		state, exists := l.attempts[key]
		if !exists {
			continue
		}
		if now.Before(state.lockedUntil) {
			if left := state.lockedUntil.Sub(now); left > remainingLockout {
				remainingLockout = left
			}
			locked = true
			continue
		}
		if !state.lockedUntil.IsZero() || now.Sub(state.firstFailed) > l.window {
			delete(l.attempts, key)
		}
	}

	if locked {
		l.lockedRejections.Add(1)
		return true, remainingLockout, 0
	}

	if state, ok := l.attempts[accountLimiterKey(ip, username)]; ok && now.Before(state.delayUntil) {
		l.delayRejections.Add(1)
		delay = state.delayUntil.Sub(now)
	}

	return false, 0, delay
}

// delayForCount returns the progressive retry delay after count failed
// attempts. The first delay applies after the third failure and doubles on each
// subsequent failure until the lockout threshold, capped at maxProgressiveDelay.
func (l *LoginRateLimiter) delayForCount(count int) time.Duration {
	if l.baseDelay <= 0 || count < progressiveDelayThreshold {
		return 0
	}
	shift := count - progressiveDelayThreshold
	if shift > 5 {
		shift = 5
	}
	d := l.baseDelay * time.Duration(1<<shift)
	if d <= 0 || d > maxProgressiveDelay {
		return maxProgressiveDelay
	}
	return d
}

// RecordFailure records a failed login attempt for the IP+username pair and
// the IP backstop, applying their respective lockouts at the threshold.
func (l *LoginRateLimiter) RecordFailure(ip, username string) (locked bool, count int, lockoutDuration time.Duration) {
	now := time.Now()

	l.mu.Lock()
	defer l.mu.Unlock()

	l.failures.Add(1)

	// Reserve room for the pair entry and the IP backstop entry before
	// inserting either, so the map can never overshoot its bound.
	needed := 0
	if _, ok := l.attempts[accountLimiterKey(ip, username)]; !ok {
		needed++
	}
	if _, ok := l.attempts[ipLimiterKey(ip)]; !ok {
		needed++
	}
	if !l.ensureCapacityLocked(now, needed) {
		// Every tracked entry is actively locked. Fail closed instead
		// of growing the map without bound.
		l.saturatedRejections.Add(1)
		slog.Error("SECURITY ALERT: login limiter saturated with locked entries; rejecting new attempts",
			"tracked_entries", len(l.attempts),
		)
		return true, 0, l.lockout
	}

	pairKey := accountLimiterKey(ip, username)
	count = l.bumpLocked(pairKey, now, l.maxAttempts, l.lockout)
	if count >= l.maxAttempts {
		locked = true
		lockoutDuration = l.lockout
	}
	if state, ok := l.attempts[pairKey]; ok {
		if count >= l.maxAttempts {
			state.delayUntil = time.Time{}
		} else if d := l.delayForCount(count); d > 0 {
			state.delayUntil = now.Add(d)
		}
	}

	ipCount := l.bumpLocked(ipLimiterKey(ip), now, l.maxAttempts, l.ipLockout)
	if ipCount >= l.maxAttempts && !locked {
		locked = true
		lockoutDuration = l.ipLockout
	}

	if locked {
		slog.Error("SECURITY ALERT: login locked out for brute-force defense",
			"ip", normalizeLimiterKey(ip),
			"username", normalizeUsername(username),
			"failed_attempts", count,
			"lockout_minutes", int(lockoutDuration.Minutes()),
		)
		return true, count, lockoutDuration
	}

	slog.Warn("Failed WebUI login attempt",
		"ip", normalizeLimiterKey(ip),
		"username", normalizeUsername(username),
		"attempt", count,
		"max_allowed", l.maxAttempts,
	)

	return false, count, 0
}

// bumpLocked increments (or creates) one entry and applies lockout at
// threshold. The caller holds l.mu.
func (l *LoginRateLimiter) bumpLocked(key string, now time.Time, threshold int, lockout time.Duration) int {
	state, exists := l.attempts[key]
	if !exists || now.Sub(state.firstFailed) > l.window || (!state.lockedUntil.IsZero() && now.After(state.lockedUntil)) {
		state = &attemptState{
			count:       1,
			firstFailed: now,
			lastFailed:  now,
		}
		l.attempts[key] = state
	} else {
		state.count++
		state.lastFailed = now
	}
	if state.count >= threshold {
		state.lockedUntil = now.Add(lockout)
	}
	return state.count
}

// RecordSuccess clears failure state for the pair and the IP backstop upon
// successful authentication.
func (l *LoginRateLimiter) RecordSuccess(ip, username string) {
	l.mu.Lock()
	delete(l.attempts, accountLimiterKey(ip, username))
	delete(l.attempts, ipLimiterKey(ip))
	l.mu.Unlock()
}

// Snapshot returns the limiter's counters for the metrics endpoint.
func (l *LoginRateLimiter) Snapshot() LimiterStats {
	l.mu.Lock()
	tracked := len(l.attempts)
	l.mu.Unlock()
	return LimiterStats{
		Tracked:             tracked,
		Failures:            l.failures.Load(),
		LockedRejections:    l.lockedRejections.Load(),
		DelayRejections:     l.delayRejections.Load(),
		SaturatedRejections: l.saturatedRejections.Load(),
	}
}

// ensureCapacityLocked makes room for needed new entries: it prunes expired
// state and then evicts least-offending unlocked entries. It returns false
// when every entry is locked (the caller fails closed). The caller holds l.mu.
func (l *LoginRateLimiter) ensureCapacityLocked(now time.Time, needed int) bool {
	for len(l.attempts)+needed > maxTrackedIPs {
		l.pruneExpiredLocked(now)
		if len(l.attempts)+needed <= maxTrackedIPs {
			return true
		}
		if !l.evictLeastOffendingLocked(now) {
			return false
		}
	}
	return true
}

func (l *LoginRateLimiter) pruneExpiredLocked(now time.Time) {
	for key, state := range l.attempts {
		lockExpired := !state.lockedUntil.IsZero() && now.After(state.lockedUntil)
		windowLapsed := now.Sub(state.firstFailed) > l.window
		if lockExpired || windowLapsed {
			delete(l.attempts, key)
		}
	}
}

func (l *LoginRateLimiter) evictLeastOffendingLocked(now time.Time) bool {
	var candidateKey string
	var candidate *attemptState

	for key, state := range l.attempts {
		if now.Before(state.lockedUntil) {
			continue
		}
		if candidate == nil ||
			state.count < candidate.count ||
			(state.count == candidate.count && state.lastFailed.Before(candidate.lastFailed)) {
			candidateKey = key
			candidate = state
		}
	}

	if candidateKey == "" {
		return false
	}
	delete(l.attempts, candidateKey)
	return true
}
