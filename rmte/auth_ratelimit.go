package main

import (
	"math"
	"strings"
	"sync"
	"time"
)

// Session auth throttling (separate from adminLogin so session failures can
// never lock out the admin panel and vice versa).
//
// Three layers work together:
//  1. Per-(clientIP, sessionID) exponential backoff: 5 free failures, then
//     1s * 2^(over) capped at 15m, forgotten after 1h. Shared across viewer
//     and host roles so switching roles cannot reset the counter, while NAT
//     peers on different sessions do not lock each other out.
//  2. Per-clientIP 1-minute failure cap (30/min across all session IDs): stops
//     a single IP from scanning distinct session IDs and burning the global
//     quota for innocent IPs.
//  3. Global 1-minute failure cap (60/min): backstop against distributed/forged
//     IP rotation.
const (
	sessionAuthFreeFailures   = 5
	sessionAuthMaxLockout     = 15 * time.Minute
	sessionAuthIPPerMin       = 30
	sessionAuthGlobalPerMin   = 60
	sessionAuthForgetAfter    = time.Hour
	sessionAuthMaxTrackedKeys = 10000
	sessionAuthMaxTrackedIPs  = 10000

	errMsgInvalidSessionOrPass = "invalid session or password"
	errMsgTooManyAuthAttempts  = "too many failed attempts, try again later"
)

type sessionAuthKey struct {
	ip        string
	sessionID string
}

type sessionAuthState struct {
	failures int
	until    time.Time
	last     time.Time
}

type sessionAuthIPWindow struct {
	start time.Time
	fails int
}

type scopedAuthLimiter struct {
	mu          sync.Mutex
	byKey       map[sessionAuthKey]*sessionAuthState
	byIP        map[string]*sessionAuthIPWindow
	globalStart time.Time
	globalFails int
	maxKeys     int
	maxIPs      int
}

func newScopedAuthLimiter() *scopedAuthLimiter {
	return &scopedAuthLimiter{
		byKey:   map[sessionAuthKey]*sessionAuthState{},
		byIP:    map[string]*sessionAuthIPWindow{},
		maxKeys: sessionAuthMaxTrackedKeys,
		maxIPs:  sessionAuthMaxTrackedIPs,
	}
}

var (
	sessionAuthLimiter = newScopedAuthLimiter()
	mcpAuthLimiter     = newScopedAuthLimiter()
)

func normalizeSessionAuthID(sessionID string) string {
	return strings.ToLower(strings.TrimSpace(sessionID))
}

func (l *scopedAuthLimiter) rollGlobalWindowLocked(now time.Time) {
	if now.Sub(l.globalStart) >= time.Minute {
		l.globalStart, l.globalFails = now, 0
	}
}

func (l *scopedAuthLimiter) evictIPWindowLocked(now time.Time) {
	for k, w := range l.byIP {
		if now.Sub(w.start) >= time.Minute {
			delete(l.byIP, k)
		}
	}
	if len(l.byIP) < l.maxIPs {
		return
	}
	// Evict only the single oldest IP window rather than wiping active scan budgets.
	var oldestKey string
	var oldestStart time.Time
	first := true
	for k, w := range l.byIP {
		if first || w.start.Before(oldestStart) {
			oldestKey = k
			oldestStart = w.start
			first = false
		}
	}
	if !first {
		delete(l.byIP, oldestKey)
	}
}

func (l *scopedAuthLimiter) evictAuthKeyLocked(now time.Time) {
	// Only prune entries genuinely older than the forget window (do NOT prune
	// merely because now.After(st.until), which would reset 1..4 failure counts
	// or recently expired lockouts).
	for k, st := range l.byKey {
		if now.Sub(st.last) > sessionAuthForgetAfter {
			delete(l.byKey, k)
		}
	}
	if len(l.byKey) < l.maxKeys {
		return
	}
	// Prefer evicting the oldest currently-unlocked entry; fall back to the
	// oldest entry overall so active lockouts are preserved as much as possible.
	var oldestUnlockedKey, oldestAnyKey sessionAuthKey
	var oldestUnlockedLast, oldestAnyLast time.Time
	hasUnlocked, hasAny := false, false
	for k, st := range l.byKey {
		if !hasAny || st.last.Before(oldestAnyLast) {
			oldestAnyKey = k
			oldestAnyLast = st.last
			hasAny = true
		}
		if !now.Before(st.until) {
			if !hasUnlocked || st.last.Before(oldestUnlockedLast) {
				oldestUnlockedKey = k
				oldestUnlockedLast = st.last
				hasUnlocked = true
			}
		}
	}
	if hasUnlocked {
		delete(l.byKey, oldestUnlockedKey)
	} else if hasAny {
		delete(l.byKey, oldestAnyKey)
	}
}

func (l *scopedAuthLimiter) allowed(ip, keyID string, now time.Time) (bool, time.Duration) {
	key := sessionAuthKey{ip: ip, sessionID: normalizeSessionAuthID(keyID)}

	l.mu.Lock()
	defer l.mu.Unlock()

	l.rollGlobalWindowLocked(now)
	if l.globalFails >= sessionAuthGlobalPerMin {
		return false, l.globalStart.Add(time.Minute).Sub(now)
	}
	if w := l.byIP[ip]; w != nil {
		if now.Sub(w.start) >= time.Minute {
			delete(l.byIP, ip)
		} else if w.fails >= sessionAuthIPPerMin {
			return false, w.start.Add(time.Minute).Sub(now)
		}
	}
	if st := l.byKey[key]; st != nil && now.Before(st.until) {
		return false, st.until.Sub(now)
	}
	return true, 0
}

func (l *scopedAuthLimiter) failed(ip, keyID string, now time.Time) {
	key := sessionAuthKey{ip: ip, sessionID: normalizeSessionAuthID(keyID)}

	l.mu.Lock()
	defer l.mu.Unlock()

	l.rollGlobalWindowLocked(now)
	l.globalFails++

	// Update per-IP 1-minute window.
	w := l.byIP[ip]
	if w == nil {
		if len(l.byIP) >= l.maxIPs {
			l.evictIPWindowLocked(now)
		}
		w = &sessionAuthIPWindow{start: now}
		l.byIP[ip] = w
	} else if now.Sub(w.start) >= time.Minute {
		w.start = now
		w.fails = 0
	}
	w.fails++

	// Update per-(ip, keyID) exponential backoff state.
	st := l.byKey[key]
	if st == nil {
		if len(l.byKey) >= l.maxKeys {
			l.evictAuthKeyLocked(now)
		}
		st = &sessionAuthState{}
		l.byKey[key] = st
	}
	if !st.last.IsZero() && now.Sub(st.last) > sessionAuthForgetAfter {
		st.failures = 0
		st.until = time.Time{}
	}
	st.failures++
	st.last = now
	if over := st.failures - sessionAuthFreeFailures; over >= 0 {
		lock := time.Duration(math.Min(float64(time.Second)*math.Pow(2, float64(over)), float64(sessionAuthMaxLockout)))
		st.until = now.Add(lock)
	}
}

func (l *scopedAuthLimiter) succeeded(ip, keyID string) {
	key := sessionAuthKey{ip: ip, sessionID: normalizeSessionAuthID(keyID)}
	l.mu.Lock()
	delete(l.byKey, key)
	l.mu.Unlock()
}

func (l *scopedAuthLimiter) reset() {
	l.mu.Lock()
	l.byKey = map[sessionAuthKey]*sessionAuthState{}
	l.byIP = map[string]*sessionAuthIPWindow{}
	l.globalStart, l.globalFails = time.Time{}, 0
	l.maxKeys = sessionAuthMaxTrackedKeys
	l.maxIPs = sessionAuthMaxTrackedIPs
	l.mu.Unlock()
}

// sessionAuthAllowed reports whether (ip, sessionID) may attempt session auth
// now, and if not, how long until the active limit clears.
func sessionAuthAllowed(ip, sessionID string, now time.Time) (bool, time.Duration) {
	return sessionAuthLimiter.allowed(ip, sessionID, now)
}

func sessionAuthFailed(ip, sessionID string, now time.Time) {
	sessionAuthLimiter.failed(ip, sessionID, now)
}

// sessionAuthSucceeded clears per-(ip, sessionID) backoff after a valid auth.
// It intentionally does not reset per-IP or global failure windows so an
// attacker cannot clear a scan budget by logging into their own session.
func sessionAuthSucceeded(ip, sessionID string) {
	sessionAuthLimiter.succeeded(ip, sessionID)
}

func resetSessionAuthLimiter() {
	sessionAuthLimiter.reset()
}

// Separate limiter for /mcp-plaintext probes so MCP token sprays never burn the
// global E2EE session auth quota.
func mcpAuthAllowed(ip, mcpID string, now time.Time) (bool, time.Duration) {
	return mcpAuthLimiter.allowed(ip, mcpID, now)
}

func mcpAuthFailed(ip, mcpID string, now time.Time) {
	mcpAuthLimiter.failed(ip, mcpID, now)
}

func mcpAuthSucceeded(ip, mcpID string) {
	mcpAuthLimiter.succeeded(ip, mcpID)
}

func resetMCPAuthLimiter() {
	mcpAuthLimiter.reset()
}
