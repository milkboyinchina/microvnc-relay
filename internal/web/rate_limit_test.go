package web

import (
	"fmt"
	"testing"
	"time"
)

func TestLoginRateLimiterLockoutAndReset(t *testing.T) {
	limiter := NewLoginRateLimiter()
	limiter.window = 1 * time.Second
	limiter.lockout = 50 * time.Millisecond
	limiter.ipLockout = 10 * time.Millisecond
	testIP := "192.168.1.50"
	user := "admin"

	// 1. Attempts 1 to 4 should not lock out
	for i := 1; i <= 4; i++ {
		locked, count, _ := limiter.RecordFailure(testIP, user)
		if locked {
			t.Fatalf("expected not locked on attempt %d", i)
		}
		if count != i {
			t.Fatalf("expected count %d, got %d", i, count)
		}
	}

	// 2. 5th attempt triggers lockout
	locked, count, lockoutDur := limiter.RecordFailure(testIP, user)
	if !locked || count != 5 || lockoutDur == 0 {
		t.Fatalf("expected locked out on 5th attempt, got locked=%v count=%d", locked, count)
	}

	// Check reports locked
	isLocked, remaining, _ := limiter.Check(testIP, user)
	if !isLocked || remaining <= 0 {
		t.Fatalf("expected Check to return locked, got %v", isLocked)
	}

	// 3. After lockout expires, IP is unlocked
	time.Sleep(60 * time.Millisecond)
	isLocked, _, _ = limiter.Check(testIP, user)
	if isLocked {
		t.Fatal("expected lockout to expire, still locked")
	}

	// 4. RecordSuccess clears state
	limiter.RecordFailure(testIP, user)
	limiter.RecordSuccess(testIP, user)
	isLocked, _, _ = limiter.Check(testIP, user)
	if isLocked {
		t.Fatal("expected clean state after RecordSuccess")
	}
}

func TestLoginRateLimiterGroupsIPv6BySlash64(t *testing.T) {
	limiter := NewLoginRateLimiter()
	for i := 0; i < limiter.maxAttempts; i++ {
		limiter.RecordFailure("2001:db8:1:2:3:4:5:6", "admin")
	}

	// Same /64, different host bits: must share the IP backstop.
	if locked, _, _ := limiter.Check("2001:db8:1:2:ffff::1", "other"); !locked {
		t.Fatal("expected addresses in the same /64 to share an IP lockout")
	}

	// Different /64: must not be locked.
	if locked, _, _ := limiter.Check("2001:db8:1:3::1", "admin"); locked {
		t.Fatal("addresses in a different /64 must not share a lockout")
	}
}

func TestLoginRateLimiterNormalizesIPv4MappedIPv6(t *testing.T) {
	limiter := NewLoginRateLimiter()
	for i := 0; i < limiter.maxAttempts; i++ {
		limiter.RecordFailure("::ffff:192.168.1.5", "admin")
	}

	if locked, _, _ := limiter.Check("192.168.1.5", "admin"); !locked {
		t.Fatal("IPv4 and IPv4-mapped IPv6 must share a lockout bucket")
	}
}

// TestLoginRateLimiterPerUsernameDimension covers DEC10: five failures on one
// account lock that pair for the full lockout while another account behind the
// same IP is only subject to the shorter IP backstop.
func TestLoginRateLimiterPerUsernameDimension(t *testing.T) {
	limiter := NewLoginRateLimiter()
	limiter.lockout = time.Hour
	limiter.ipLockout = 5 * time.Millisecond
	ip := "10.9.9.9"

	for i := 0; i < limiter.maxAttempts; i++ {
		limiter.RecordFailure(ip, "alice")
	}

	// alice is locked by the pair dimension.
	if locked, _, _ := limiter.Check(ip, "alice"); !locked {
		t.Fatal("expected the attacked username to stay locked")
	}

	// Wait out the short IP backstop: bob must be free again.
	time.Sleep(10 * time.Millisecond)
	if locked, _, _ := limiter.Check(ip, "bob"); locked {
		t.Fatal("a different username must not inherit the full lockout")
	}
	// alice is still locked by the pair entry.
	if locked, _, _ := limiter.Check(ip, "alice"); !locked {
		t.Fatal("pair lockout must outlive the IP backstop")
	}
}

func TestLoginRateLimiterUsernameCaseFolded(t *testing.T) {
	limiter := NewLoginRateLimiter()
	for i := 0; i < limiter.maxAttempts; i++ {
		limiter.RecordFailure("10.1.1.1", "Admin")
	}
	if locked, _, _ := limiter.Check("10.1.1.1", " admin "); !locked {
		t.Fatal("username spelling variants must share one bucket")
	}
}

func TestLoginRateLimiterEvictsLeastOffendingUnlockedEntry(t *testing.T) {
	limiter := NewLoginRateLimiter()
	now := time.Now()

	limiter.mu.Lock()
	for i := 0; i < maxTrackedIPs; i++ {
		key := fmt.Sprintf("10.0.%d.%d", i/256, i%256)
		limiter.attempts[key] = &attemptState{
			count:       1,
			firstFailed: now,
			lastFailed:  now.Add(time.Duration(i) * time.Millisecond),
		}
	}
	limiter.mu.Unlock()

	// The map is full. A new failure must evict the oldest least-offending
	// unlocked entry rather than growing without bound.
	limiter.RecordFailure("192.0.2.1", "bob")

	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	if len(limiter.attempts) != maxTrackedIPs {
		t.Fatalf("expected bounded map of %d entries, got %d", maxTrackedIPs, len(limiter.attempts))
	}
	if _, ok := limiter.attempts["10.0.0.0"]; ok {
		t.Fatal("expected oldest least-offending unlocked entry to be evicted")
	}
	if _, ok := limiter.attempts[accountLimiterKey("192.0.2.1", "bob")]; !ok {
		t.Fatal("expected the new pair failure to be tracked")
	}
	if _, ok := limiter.attempts[ipLimiterKey("192.0.2.1")]; !ok {
		t.Fatal("expected the new IP backstop failure to be tracked")
	}
}

func TestLoginRateLimiterFailsClosedWhenAllEntriesAreLocked(t *testing.T) {
	limiter := NewLoginRateLimiter()
	now := time.Now()

	limiter.mu.Lock()
	for i := 0; i < maxTrackedIPs; i++ {
		key := fmt.Sprintf("10.0.%d.%d", i/256, i%256)
		limiter.attempts[key] = &attemptState{
			count:       limiter.maxAttempts,
			firstFailed: now,
			lastFailed:  now,
			lockedUntil: now.Add(time.Hour),
		}
	}
	limiter.mu.Unlock()

	locked, _, _ := limiter.RecordFailure("192.0.2.1", "bob")
	if !locked {
		t.Fatal("expected a saturated all-locked limiter to fail closed")
	}

	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	if len(limiter.attempts) != maxTrackedIPs {
		t.Fatalf("expected the map to remain bounded at %d entries, got %d", maxTrackedIPs, len(limiter.attempts))
	}
}

func TestLoginRateLimiterDelayProgression(t *testing.T) {
	limiter := NewLoginRateLimiter()
	limiter.baseDelay = time.Second

	cases := []struct {
		count int
		want  time.Duration
	}{
		{count: 2, want: 0},
		{count: 3, want: time.Second},
		{count: 4, want: 2 * time.Second},
		{count: 5, want: 4 * time.Second},
		{count: 10, want: maxProgressiveDelay},
	}
	for _, tc := range cases {
		if got := limiter.delayForCount(tc.count); got != tc.want {
			t.Errorf("delayForCount(%d) = %v, want %v", tc.count, got, tc.want)
		}
	}
}

func TestLoginRateLimiterDelayExpiresAndEscalates(t *testing.T) {
	limiter := NewLoginRateLimiter()
	limiter.baseDelay = 20 * time.Millisecond
	ip, user := "10.2.3.4", "admin"

	for i := 1; i <= progressiveDelayThreshold; i++ {
		locked, count, _ := limiter.RecordFailure(ip, user)
		if locked || count != i {
			t.Fatalf("failure %d: locked=%v count=%d", i, locked, count)
		}
	}

	// The delay gate blocks immediately after the third failure...
	locked, _, delay := limiter.Check(ip, user)
	if locked {
		t.Fatal("expected delay, not lockout, after 3 failures")
	}
	if delay <= 0 || delay > limiter.baseDelay {
		t.Fatalf("delay after 3 failures = %v, want (0, %v]", delay, limiter.baseDelay)
	}

	// ...but not forever: once the time window passes, verification is allowed.
	time.Sleep(2*limiter.baseDelay + 10*time.Millisecond)
	locked, _, delay = limiter.Check(ip, user)
	if locked || delay != 0 {
		t.Fatalf("after delay expiry: locked=%v delay=%v, want false/0", locked, delay)
	}

	// The fourth failure increments the count and re-arms a longer delay.
	locked, count, _ := limiter.RecordFailure(ip, user)
	if locked || count != 4 {
		t.Fatalf("4th failure: locked=%v count=%d, want false/4", locked, count)
	}
	_, _, delay = limiter.Check(ip, user)
	if delay <= limiter.baseDelay || delay > 2*limiter.baseDelay {
		t.Fatalf("delay after 4 failures = %v, want (%v, %v]", delay, limiter.baseDelay, 2*limiter.baseDelay)
	}

	time.Sleep(3*limiter.baseDelay + 10*time.Millisecond)
	locked, _, delay = limiter.Check(ip, user)
	if locked || delay != 0 {
		t.Fatalf("after 4th delay expiry: locked=%v delay=%v, want false/0", locked, delay)
	}

	// The fifth failure now reaches the full lockout.
	locked, count, lockoutDur := limiter.RecordFailure(ip, user)
	if !locked || count != 5 || lockoutDur != limiter.lockout {
		t.Fatalf("5th failure: locked=%v count=%d lockout=%v, want true/5/%v", locked, count, lockoutDur, limiter.lockout)
	}
	if locked, _, _ := limiter.Check(ip, user); !locked {
		t.Fatal("expected lockout after 5th failure")
	}
}

func TestLoginRateLimiterMetrics(t *testing.T) {
	limiter := NewLoginRateLimiter()
	limiter.lockout = 50 * time.Millisecond
	limiter.ipLockout = 10 * time.Millisecond

	for i := 0; i < limiter.maxAttempts; i++ {
		limiter.RecordFailure("172.16.0.9", "carol")
	}
	// A locked check must be counted.
	if locked, _, _ := limiter.Check("172.16.0.9", "carol"); !locked {
		t.Fatal("expected locked")
	}

	stats := limiter.Snapshot()
	if stats.Failures != uint64(limiter.maxAttempts) {
		t.Fatalf("Failures = %d, want %d", stats.Failures, limiter.maxAttempts)
	}
	if stats.LockedRejections != 1 {
		t.Fatalf("LockedRejections = %d, want 1", stats.LockedRejections)
	}
	if stats.Tracked == 0 {
		t.Fatal("expected tracked entries")
	}
}
