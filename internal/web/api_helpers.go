package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

func (a *APIHandler) getBindErrors() map[string]string {
	if a.bindErrorsGetter != nil {
		return a.bindErrorsGetter()
	}
	return nil
}

// methodNotAllowed writes the unified JSON 405 response with an Allow header.
func methodNotAllowed(w http.ResponseWriter, allowed ...string) {
	w.Header().Set("Allow", strings.Join(allowed, ", "))
	writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	// API responses may carry session state or device data; never cache them.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// Audit ring (plan B10, §4.4): 256 fixed entries of at most 512 bytes each
// (ts 8B + time 24B + four capped strings <= 272B + a ~90B struct header), so
// the whole ring is <= 128 KiB. Fixed array + overwrite: never grows.
const (
	auditRingSize   = 256
	auditMaxActorIP = 48
	auditMaxAction  = 48
	auditMaxTarget  = 128
	auditMaxOutcome = 48
)

// AuditEntry is one security-relevant event: who (actor IP), what (action),
// on which object (target) and how it ended (outcome).
type AuditEntry struct {
	Timestamp int64  `json:"timestamp"`
	Time      string `json:"time"`
	ActorIP   string `json:"actor_ip"`
	Action    string `json:"action"`
	Target    string `json:"target"`
	Outcome   string `json:"outcome"`
}

type auditRing struct {
	mu      sync.Mutex
	entries [auditRingSize]AuditEntry
	next    int
	count   int
}

func newAuditRing() *auditRing {
	return &auditRing{}
}

// clampAuditField strips control characters and enforces the per-field byte
// cap without splitting a UTF-8 rune.
func clampAuditField(s string, max int) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	out := b.String()
	if len(out) <= max {
		return out
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(out[cut]) {
		cut--
	}
	return out[:cut]
}

// Record appends one entry, overwriting the oldest at capacity.
func (r *auditRing) Record(ip, action, target, outcome string) {
	now := time.Now()
	entry := AuditEntry{
		Timestamp: now.UnixMilli(),
		Time:      now.Format("2006-01-02 15:04:05"),
		ActorIP:   clampAuditField(ip, auditMaxActorIP),
		Action:    clampAuditField(action, auditMaxAction),
		Target:    clampAuditField(target, auditMaxTarget),
		Outcome:   clampAuditField(outcome, auditMaxOutcome),
	}

	r.mu.Lock()
	r.entries[r.next] = entry
	r.next = (r.next + 1) % auditRingSize
	if r.count < auditRingSize {
		r.count++
	}
	r.mu.Unlock()
}

// Snapshot returns the entries in chronological order.
func (r *auditRing) Snapshot() []AuditEntry {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make([]AuditEntry, 0, r.count)
	start := r.next - r.count
	if start < 0 {
		start += auditRingSize
	}
	for i := 0; i < r.count; i++ {
		out = append(out, r.entries[(start+i)%auditRingSize])
	}
	return out
}

// Len returns the number of stored entries.
func (r *auditRing) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.count
}

// recordAudit stores one event attributed to the request's source address.
func (a *APIHandler) recordAudit(r *http.Request, action, target, outcome string) {
	if a.audit == nil {
		return
	}
	a.audit.Record(ExtractClientIP(r), action, target, outcome)
}
