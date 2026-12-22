package logger

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/milkboyinchina/microvnc-relay/internal/config"
)

func TestInMemoryLoggerZeroDisk(t *testing.T) {
	tmpDir := t.TempDir()
	logFile := filepath.Join(tmpDir, "should-not-exist.log")

	var stderrBuf bytes.Buffer
	cfg := config.LoggingConfig{
		DiskLogging:         false, // Default: zero disk writes
		LogLevel:            "info",
		LogFile:             logFile,
		InMemoryBufferLines: 3,
	}

	l, err := New(cfg, &stderrBuf)
	if err != nil {
		t.Fatalf("New logger failed: %v", err)
	}
	defer l.Close()

	slogger := slog.New(l)
	slogger.Debug("debug message should be filtered")
	slogger.Info("first message", "port", 5900)
	slogger.Warn("second message")
	slogger.Error("third message")
	slogger.Info("fourth message") // Overwrites "first message" in capacity-3 ring buffer

	// Verify disk file was NOT created when DiskLogging is false
	if _, err := os.Stat(logFile); !os.IsNotExist(err) {
		t.Errorf("expected no disk log file when DiskLogging=false, but file exists")
	}

	entries := l.Entries()
	if len(entries) != 3 {
		t.Fatalf("expected 3 entries in ring buffer, got %d", len(entries))
	}

	if !strings.Contains(entries[0].Formatted, "second message") || !strings.Contains(entries[2].Formatted, "fourth message") {
		t.Errorf("unexpected ring buffer entries: %+v", entries)
	}

	if !strings.Contains(stderrBuf.String(), "port=5900") {
		t.Errorf("expected stderr output to contain 'port=5900', got: %s", stderrBuf.String())
	}

	l.Reset()
	if len(l.Entries()) != 0 {
		t.Errorf("expected 0 entries after Reset, got %d", len(l.Entries()))
	}
}

func TestDiskLoggingWhenExplicitlyEnabled(t *testing.T) {
	tmpDir := t.TempDir()
	logFile := filepath.Join(tmpDir, "app.log")

	var stderrBuf bytes.Buffer
	cfg := config.LoggingConfig{
		DiskLogging:         true,
		LogLevel:            "debug",
		LogFile:             logFile,
		MaxSizeMB:           1,
		MaxBackups:          1,
		InMemoryBufferLines: 10,
	}

	l, err := New(cfg, &stderrBuf)
	if err != nil {
		t.Fatalf("New logger failed: %v", err)
	}

	slogger := slog.New(l)
	slogger.Debug("disk test line", "mode", 2)

	if err := l.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("Failed to read disk log file: %v", err)
	}
	if !strings.Contains(string(data), "disk test line") {
		t.Errorf("disk log missing expected content, got: %s", string(data))
	}
}

// TestLoggerConcurrentClonesShareSink drives WithAttrs clones from several
// goroutines into a plain bytes.Buffer. Without a shared sink lock the buffer
// races (caught by -race) and lines interleave; the ring must stay bounded.
func TestLoggerConcurrentClonesShareSink(t *testing.T) {
	var stderrBuf bytes.Buffer
	l, err := New(config.LoggingConfig{
		LogLevel:            "debug",
		InMemoryBufferLines: 8,
	}, &stderrBuf)
	if err != nil {
		t.Fatalf("New logger failed: %v", err)
	}
	defer l.Close()

	base := slog.New(l)
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			clone := base.With("worker", worker).WithGroup("test")
			for i := 0; i < 50; i++ {
				clone.Info("concurrent line", "i", i)
			}
		}(worker)
	}
	wg.Wait()

	entries := l.Entries()
	if len(entries) != 8 {
		t.Fatalf("expected ring bounded at 8 entries, got %d", len(entries))
	}
	for _, e := range entries {
		if len(e.Formatted) > maxLogEntryBytes {
			t.Fatalf("entry exceeds %d byte cap: %d", maxLogEntryBytes, len(e.Formatted))
		}
	}
	// 8 workers * 50 lines, each written exactly once and terminated.
	if got := strings.Count(stderrBuf.String(), "\n"); got != 400 {
		t.Fatalf("expected 400 complete stderr lines, got %d", got)
	}
}

// TestLoggerConcurrentCloneOrderingAndRingBounds covers E5 (F62): many
// goroutines concurrently create logger clones (WithAttrs/WithGroup) and
// write through them into the shared sink. Assertions:
//  1. no data races — the -race run is the actual detector; bytes.Buffer
//     writes are serialized by the shared sink lock (logger.go:143-148),
//  2. per-writer ordering: each worker's i=0..N-1 lines appear in stderr
//     in exactly that order (no interleaving or loss within a writer),
//  3. the ring stays bounded: len == capacity and Cap() unchanged after
//     far more pushes than capacity (O(1) overwrite, no growth),
//  4. every stored entry respects the per-entry byte cap,
//  5. clone isolation: the parent never inherits clone attrs/groups.
func TestLoggerConcurrentCloneOrderingAndRingBounds(t *testing.T) {
	var stderrBuf bytes.Buffer
	const capacity = 64
	l, err := New(config.LoggingConfig{
		LogLevel:            "debug",
		InMemoryBufferLines: capacity,
	}, &stderrBuf)
	if err != nil {
		t.Fatalf("New logger failed: %v", err)
	}
	defer l.Close()

	if got := l.ring.Cap(); got != capacity {
		t.Fatalf("ring capacity = %d, want %d", got, capacity)
	}

	base := slog.New(l)
	const workers = 12
	const perWorker = 40

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			// Clone creation happens concurrently inside each goroutine:
			// WithAttrs/WithGroup must not mutate the shared parent state.
			clone := base.
				With("worker", w).
				WithGroup("grp").
				With("phase", "write")
			for i := 0; i < perWorker; i++ {
				clone.Info(fmt.Sprintf("line-%d-%d", w, i), "i", i)
			}
		}(w)
	}
	wg.Wait()

	// Clone isolation: the parent must not inherit clone attrs or groups.
	base.Info("parent-after-clones")

	// 2. Per-writer ordering in stderr. sanitizeLogText guarantees no
	// embedded newlines, so splitting on "\n" is safe.
	lineRe := regexp.MustCompile(`line-(\d+)-(\d+)`)
	raw := stderrBuf.String()
	if !strings.HasSuffix(raw, "\n") {
		t.Fatalf("stderr does not end with a newline: %q", raw[max(0, len(raw)-40):])
	}
	lines := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")
	if len(lines) != workers*perWorker+1 {
		t.Fatalf("expected %d stderr lines, got %d", workers*perWorker+1, len(lines))
	}
	seen := make(map[int][]int, workers)
	for _, ln := range lines[:len(lines)-1] {
		m := lineRe.FindStringSubmatch(ln)
		if m == nil {
			t.Fatalf("unexpected stderr line (interleaved or corrupted): %q", ln)
		}
		w, errW := strconv.Atoi(m[1])
		i, errI := strconv.Atoi(m[2])
		if errW != nil || errI != nil {
			t.Fatalf("unparsable line index in %q", ln)
		}
		seen[w] = append(seen[w], i)
	}
	for w := 0; w < workers; w++ {
		got := seen[w]
		if len(got) != perWorker {
			t.Fatalf("worker %d wrote %d lines, want %d", w, len(got), perWorker)
		}
		for i, v := range got {
			if v != i {
				t.Fatalf("worker %d ordering broken: position %d holds i=%d", w, i, v)
			}
		}
	}
	// The parent line must be last and carry no clone attrs/groups.
	last := lines[len(lines)-1]
	if !strings.Contains(last, "parent-after-clones") {
		t.Fatalf("expected parent line last, got %q", last)
	}
	if strings.Contains(last, "worker=") || strings.Contains(last, "grp.") {
		t.Fatalf("parent inherited clone attrs/groups: %q", last)
	}

	// 3. Ring bounded at capacity with unchanged Cap() (O(1) overwrite).
	entries := l.Entries()
	if len(entries) != capacity {
		t.Fatalf("ring length = %d, want %d (bounded, O(1) overwrite)", len(entries), capacity)
	}
	if got := l.ring.Cap(); got != capacity {
		t.Fatalf("ring Cap() changed from %d to %d (ring grew)", capacity, got)
	}
	// 4. Per-entry byte cap.
	for _, e := range entries {
		if len(e.Formatted) > maxLogEntryBytes {
			t.Fatalf("entry exceeds %d byte cap: %d", maxLogEntryBytes, len(e.Formatted))
		}
	}
}

func TestLoggerClampsCapacityAndEntrySize(t *testing.T) {
	l, err := New(config.LoggingConfig{
		LogLevel:            "info",
		InMemoryBufferLines: 100000,
	}, io.Discard)
	if err != nil {
		t.Fatalf("New logger failed: %v", err)
	}
	defer l.Close()

	if got := l.ring.Cap(); got != maxLogEntries {
		t.Fatalf("expected capacity clamped to %d, got %d", maxLogEntries, got)
	}

	huge := strings.Repeat("A", 10000)
	slog.New(l).Info("huge value", "blob", huge)

	entries := l.Entries()
	if len(entries) != 1 {
		t.Fatalf("expected one entry, got %d", len(entries))
	}
	if got := len(entries[0].Formatted); got > maxLogEntryBytes {
		t.Fatalf("entry length %d exceeds cap %d", got, maxLogEntryBytes)
	}
	if !strings.HasSuffix(entries[0].Formatted, logTruncationSuffix) {
		t.Fatalf("expected truncation marker, got suffix %q", entries[0].Formatted[len(entries[0].Formatted)-20:])
	}
}

func TestLoggerSanitizesControlCharacters(t *testing.T) {
	l, err := New(config.LoggingConfig{LogLevel: "info", InMemoryBufferLines: 4}, io.Discard)
	if err != nil {
		t.Fatalf("New logger failed: %v", err)
	}
	defer l.Close()

	slog.New(l).Info("evil\x1b[31mred\x1b[0m name", "raw", "bell\x07nul\x00")
	entries := l.Entries()
	if len(entries) != 1 {
		t.Fatalf("expected one entry, got %d", len(entries))
	}
	if strings.ContainsAny(entries[0].Formatted, "\x1b\x07\x00") {
		t.Fatalf("control characters survived sanitization: %q", entries[0].Formatted)
	}
	if !strings.Contains(entries[0].Formatted, "evilred name") {
		t.Fatalf("expected readable sanitized text, got %q", entries[0].Formatted)
	}
}

// TestLoggerSanitizesC1AndBidi covers R-09: C1 controls (U+0080-U+009F) and
// bidi overrides must not reach a terminal, while normal UTF-8 is preserved.
func TestLoggerSanitizesC1AndBidi(t *testing.T) {
	l, err := New(config.LoggingConfig{LogLevel: "info", InMemoryBufferLines: 4}, io.Discard)
	if err != nil {
		t.Fatalf("New logger failed: %v", err)
	}
	defer l.Close()

	evil := "c1:\u0085\u009b bidi:\u202e\u2066 keep: h\u00e9llo \u4e16\u754c"
	slog.New(l).Info(evil)
	entries := l.Entries()
	if len(entries) != 1 {
		t.Fatalf("expected one entry, got %d", len(entries))
	}
	got := entries[0].Formatted
	if strings.ContainsAny(got, "\u0085\u009b\u202e\u2066") {
		t.Fatalf("C1/bidi controls survived sanitization: %q", got)
	}
	if !strings.Contains(got, "h\u00e9llo \u4e16\u754c") {
		t.Fatalf("normal UTF-8 was mangled: %q", got)
	}
}

// TestLoggerWarnsWhenCapacityClamped covers R-03b: the clamp must be visible
// to the operator instead of silently discarding the configured value.
func TestLoggerWarnsWhenCapacityClamped(t *testing.T) {
	var stderrBuf bytes.Buffer
	l, err := New(config.LoggingConfig{LogLevel: "error", InMemoryBufferLines: 100000}, &stderrBuf)
	if err != nil {
		t.Fatalf("New logger failed: %v", err)
	}
	defer l.Close()

	warning := stderrBuf.String()
	if !strings.Contains(warning, "in_memory_buffer_lines=100000") || !strings.Contains(warning, "512") {
		t.Fatalf("expected an operator-visible clamp warning, got %q", warning)
	}
	if got := l.ring.Cap(); got != maxLogEntries {
		t.Fatalf("expected capacity clamped to %d, got %d", maxLogEntries, got)
	}
}
