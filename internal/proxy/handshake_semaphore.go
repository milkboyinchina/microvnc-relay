package proxy

import (
	"log/slog"
	"net"
)

// acquireHandshakeSlot takes one slot from the process-wide pending-handshake
// semaphore shared by Mode 1 and Mode 2, so max_pending_handshakes bounds the
// whole process rather than each listener group independently.
//
// On success it returns an idempotent release function; the caller must call
// it exactly once when the pre-auth phase ends. Calling it more than once (for
// example an early release plus a deferred no-op second call) is safe.
//
// On failure the rejection is recorded on the admission controller, the
// caller-supplied warning is logged with attrs, and conn is reset via
// RejectConn; ok is false and the caller must return without touching conn.
//
// A nil semaphore disables gating entirely: ok is true and the release
// function is a no-op.
func acquireHandshakeSlot(sem *Semaphore, admission *AdmissionController, log *slog.Logger, conn net.Conn, rejectMsg string, attrs ...any) (release func(), ok bool) {
	if sem == nil {
		return func() {}, true
	}
	if !sem.TryAcquire() {
		if admission != nil {
			admission.RecordHandshakeRejection()
		}
		log.Warn(rejectMsg, attrs...)
		RejectConn(conn)
		return nil, false
	}
	held := true
	return func() {
		if held {
			held = false
			sem.Release()
		}
	}, true
}
