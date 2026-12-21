package proxy

import (
	"log/slog"
	"net"
	"testing"

	"github.com/milkboyinchina/microvnc-relay/internal/config"
)

func TestAcquireHandshakeSlotNilSemaphoreBypassesGating(t *testing.T) {
	release, ok := acquireHandshakeSlot(nil, nil, slog.Default(), nil, "unused")
	if !ok {
		t.Fatal("expected a nil semaphore to bypass gating")
	}
	release() // no-op; must not panic
}

func TestAcquireHandshakeSlotRejectsWhenFull(t *testing.T) {
	sem := NewSemaphore(1)
	ac := NewAdmissionController(config.ConnectionLimitsConfig{})
	if !sem.TryAcquire() {
		t.Fatal("expected the slot to be free")
	}

	clientConn, peer := net.Pipe()
	defer peer.Close()

	release, ok := acquireHandshakeSlot(sem, ac, slog.Default(), clientConn,
		"test reject", "device_id", "dev-1")
	if ok {
		t.Fatal("expected rejection when the semaphore is full")
	}
	if release != nil {
		t.Fatal("expected a nil release function on rejection")
	}
	if snap := ac.Snapshot(); snap.RejectedHandshake != 1 {
		t.Fatalf("expected 1 recorded handshake rejection, got %d", snap.RejectedHandshake)
	}
	if sem.Rejected() != 1 {
		t.Fatalf("expected 1 semaphore rejection, got %d", sem.Rejected())
	}
	// RejectConn must have closed the connection: the peer sees an error.
	if _, err := peer.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected the rejected connection to be closed")
	}
}

func TestAcquireHandshakeSlotReleaseIsIdempotent(t *testing.T) {
	sem := NewSemaphore(1)

	release, ok := acquireHandshakeSlot(sem, nil, slog.Default(), nil, "unused")
	if !ok {
		t.Fatal("expected the first acquire to succeed")
	}
	if sem.Len() != 1 {
		t.Fatalf("expected 1 occupied slot, got %d", sem.Len())
	}

	// Early release plus a deferred second call is the mode1/mode2-viewer
	// pattern: the second call must not release a foreign slot.
	release()
	release()
	if sem.Len() != 0 {
		t.Fatalf("expected 0 occupied slots after release, got %d", sem.Len())
	}
	if !sem.TryAcquire() {
		t.Fatal("expected the slot to be reusable after release")
	}
	sem.Release()
}

func TestAcquireHandshakeSlotSharedAcrossManagers(t *testing.T) {
	// One slot shared by both managers: an acquire through the helper must be
	// visible to the other manager's gate, and release must free it.
	cfg := config.DefaultConfig()
	cfg.ConnectionLimits.MaxPendingHandshakes = 1
	meter := NewTrafficMeter(false)

	m1 := NewMode1Manager(cfg, meter, nil)
	m2 := NewMode2Manager(cfg, meter, nil)
	shared := NewSemaphore(1)
	m1.SetHandshakeSemaphore(shared)
	m2.SetHandshakeSemaphore(shared)

	release, ok := acquireHandshakeSlot(m1.handshakeSem, m1.admission, m1.log, nil, "unused")
	if !ok {
		t.Fatal("expected Mode 1 to acquire the shared slot")
	}
	if _, ok := acquireHandshakeSlot(m2.handshakeSem, m2.admission, m2.log, nil, "unused"); ok {
		t.Fatal("expected Mode 2 to be rejected while Mode 1 holds the only slot")
	}
	release()
	if _, ok := acquireHandshakeSlot(m2.handshakeSem, m2.admission, m2.log, nil, "unused"); !ok {
		t.Fatal("expected Mode 2 to acquire after Mode 1 released")
	}
}
