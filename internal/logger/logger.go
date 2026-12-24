package logger

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/milkboyinchina/microvnc-relay/internal/config"
	"github.com/milkboyinchina/microvnc-relay/internal/telemetry"
)

const (
	// maxLogEntries clamps logging.in_memory_buffer_lines. Together with the
	// per-entry cap this bounds the ring at ~1 MiB plus per-entry headers.
	maxLogEntries = 512
	// maxLogEntryBytes caps one stored/formatted log line. Long values are
	// truncated so a single hostile field cannot pin memory forever.
	maxLogEntryBytes = 2 * 1024
	// logTruncationSuffix marks a line shortened to maxLogEntryBytes.
	logTruncationSuffix = "...[truncated]"
)

// LogEntry represents a single structured log record stored in the in-memory ring buffer.
type LogEntry struct {
	Timestamp int64  `json:"timestamp"`
	Time      string `json:"time"`
	Level     string `json:"level"`
	Formatted string `json:"formatted"`
}

// logSink serializes writes to stderr and the optional disk file. It is shared
// by every clone produced by WithAttrs/WithGroup so concurrent handlers cannot
// interleave output or race on the rotating file state.
type logSink struct {
	mu     sync.Mutex
	stderr io.Writer
	disk   *rotatingFileWriter
}

// Logger manages structured logging to stderr, an in-memory fixed-capacity ring buffer,
// and an optional size-rotated disk file (disabled by default to protect SD/eMMC flash).
type Logger struct {
	ring     *telemetry.RingBuffer[LogEntry]
	minLevel slog.Level
	sink     *logSink
	attrs    []slog.Attr
	groups   []string
}

// New initializes a Logger from LoggingConfig and sets it as the default slog logger.
func New(cfg config.LoggingConfig, stderrOut io.Writer) (*Logger, error) {
	if stderrOut == nil {
		stderrOut = os.Stderr
	}

	capacity := cfg.InMemoryBufferLines
	if capacity <= 0 {
		capacity = 500
	}
	// config.Validate clamps the same value; clamp again here so callers that
	// construct LoggingConfig directly (tests, embedders) stay bounded.
	if capacity > maxLogEntries {
		// Operator-visible warning, written straight to the sink so it is not
		// filtered by the configured log level.
		fmt.Fprintf(stderrOut, "WARN logging.in_memory_buffer_lines=%d exceeds the %d-line cap; clamping to protect memory\n",
			cfg.InMemoryBufferLines, maxLogEntries)
		capacity = maxLogEntries
	}

	l := &Logger{
		ring:     telemetry.NewRingBuffer[LogEntry](capacity),
		minLevel: parseLevel(cfg.LogLevel),
		sink:     &logSink{stderr: stderrOut},
	}

	if cfg.DiskLogging && strings.TrimSpace(cfg.LogFile) != "" {
		rw, err := newRotatingFileWriter(cfg.LogFile, cfg.MaxSizeMB, cfg.MaxBackups)
		if err != nil {
			return nil, fmt.Errorf("init disk logger: %w", err)
		}
		l.sink.disk = rw
	}

	return l, nil
}

// SetAsDefault installs this logger as the global slog default logger.
func (l *Logger) SetAsDefault() {
	slog.SetDefault(slog.New(l))
}

// Enabled implements slog.Handler.
func (l *Logger) Enabled(_ context.Context, level slog.Level) bool {
	return level >= l.minLevel
}

// Handle implements slog.Handler.
func (l *Logger) Handle(_ context.Context, r slog.Record) error {
	var buf bytes.Buffer
	ts := r.Time
	if ts.IsZero() {
		ts = time.Now()
	}
	timeStr := ts.Format("2006-01-02 15:04:05.000")

	buf.WriteString(timeStr)
	buf.WriteString(" [")
	buf.WriteString(r.Level.String())
	buf.WriteString("] ")
	buf.WriteString(r.Message)

	// Format pre-attached handler attributes
	for _, a := range l.attrs {
		formatAttr(&buf, l.groups, a)
	}

	// Format record attributes
	r.Attrs(func(a slog.Attr) bool {
		formatAttr(&buf, l.groups, a)
		return true
	})

	formattedLine := clampLogLine(sanitizeLogText(buf.String()))

	// 1. Push into fixed-size O(1) in-memory ring buffer
	l.ring.Push(LogEntry{
		Timestamp: ts.UnixMilli(),
		Time:      timeStr,
		Level:     r.Level.String(),
		Formatted: formattedLine,
	})

	// 2. Write to stderr and optional disk file through the shared sink lock
	line := []byte(formattedLine + "\n")
	l.sink.mu.Lock()
	_, _ = l.sink.stderr.Write(line)
	if l.sink.disk != nil {
		_, _ = l.sink.disk.Write(line)
	}
	l.sink.mu.Unlock()

	return nil
}

// WithAttrs implements slog.Handler.
func (l *Logger) WithAttrs(attrs []slog.Attr) slog.Handler {
	clonedAttrs := make([]slog.Attr, len(l.attrs)+len(attrs))
	copy(clonedAttrs, l.attrs)
	copy(clonedAttrs[len(l.attrs):], attrs)

	return &Logger{
		ring:     l.ring,
		minLevel: l.minLevel,
		sink:     l.sink,
		attrs:    clonedAttrs,
		groups:   l.groups,
	}
}

// WithGroup implements slog.Handler.
func (l *Logger) WithGroup(name string) slog.Handler {
	if name == "" {
		return l
	}
	clonedGroups := make([]string, len(l.groups)+1)
	copy(clonedGroups, l.groups)
	clonedGroups[len(l.groups)] = name

	return &Logger{
		ring:     l.ring,
		minLevel: l.minLevel,
		sink:     l.sink,
		attrs:    l.attrs,
		groups:   clonedGroups,
	}
}

// Entries returns a chronological snapshot of recent logs from the in-memory ring buffer.
func (l *Logger) Entries() []LogEntry {
	return l.ring.Snapshot()
}

// Reset clears all entries in the in-memory log ring buffer.
func (l *Logger) Reset() {
	l.ring.Reset()
}

// Close cleanly closes the underlying disk log file if disk logging was enabled.
func (l *Logger) Close() error {
	l.sink.mu.Lock()
	defer l.sink.mu.Unlock()
	if l.sink.disk != nil {
		return l.sink.disk.Close()
	}
	return nil
}

func formatAttr(buf *bytes.Buffer, groups []string, a slog.Attr) {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return
	}
	buf.WriteByte(' ')
	for _, g := range groups {
		buf.WriteString(g)
		buf.WriteByte('.')
	}
	buf.WriteString(a.Key)
	buf.WriteByte('=')
	buf.WriteString(fmt.Sprint(a.Value.Any()))
}

// clampLogLine enforces the per-entry byte ceiling without splitting UTF-8.
func clampLogLine(s string) string {
	if len(s) <= maxLogEntryBytes {
		return s
	}
	cut := maxLogEntryBytes - len(logTruncationSuffix)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + logTruncationSuffix
}

// sanitizeLogText removes ANSI escape sequences and control characters so a
// hostile field value cannot inject terminal escapes into stderr/journal or
// the in-memory ring. Tabs are preserved; C0 and C1 controls become spaces,
// Unicode bidi controls are dropped, and invalid UTF-8 bytes are discarded.
func sanitizeLogText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		if c == 0x1b { // ESC: drop CSI, OSC and other escape sequences
			i++
			switch {
			case i < len(s) && s[i] == '[': // CSI ... final byte 0x40-0x7e
				i++
				for i < len(s) {
					ch := s[i]
					i++
					if ch >= 0x40 && ch <= 0x7e {
						break
					}
				}
			case i < len(s) && s[i] == ']': // OSC ... BEL or ST
				i++
				for i < len(s) {
					if s[i] == 0x07 {
						i++
						break
					}
					if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
						i += 2
						break
					}
					i++
				}
			case i < len(s):
				i++
			}
			continue
		}
		if c < utf8.RuneSelf {
			if (c < 0x20 && c != '\t') || c == 0x7f {
				b.WriteByte(' ')
			} else {
				b.WriteByte(c)
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			// Invalid byte: never forward raw high bytes to a terminal.
			i++
			continue
		}
		if isUnsafeLogRune(r) {
			b.WriteByte(' ')
		} else {
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}

// isUnsafeLogRune reports non-ASCII runes that can still drive a terminal or
// visually reorder a log line: C1 controls and Unicode bidi controls.
func isUnsafeLogRune(r rune) bool {
	switch {
	case r >= 0x80 && r <= 0x9f: // C1 controls
		return true
	case r == 0x061c, r == 0x200e, r == 0x200f: // ALM, LRM, RLM
		return true
	case r >= 0x202a && r <= 0x202e: // bidi embeddings and overrides
		return true
	case r >= 0x2066 && r <= 0x2069: // bidi isolates
		return true
	default:
		return false
	}
}

func parseLevel(lvl string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(lvl)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// rotatingFileWriter implements a simple size-bounded log file rotator.
type rotatingFileWriter struct {
	path       string
	maxBytes   int64
	maxBackups int
	file       *os.File
	currBytes  int64
}

func newRotatingFileWriter(path string, maxSizeMB int, maxBackups int) (*rotatingFileWriter, error) {
	if maxSizeMB <= 0 {
		maxSizeMB = 5
	}
	if maxBackups < 0 {
		maxBackups = 2
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return nil, err
	}

	rw := &rotatingFileWriter{
		path:       path,
		maxBytes:   int64(maxSizeMB) * 1024 * 1024,
		maxBackups: maxBackups,
	}

	if err := rw.openExistingOrNew(); err != nil {
		return nil, err
	}
	return rw, nil
}

func (rw *rotatingFileWriter) openExistingOrNew() error {
	f, err := os.OpenFile(rw.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	rw.file = f
	rw.currBytes = info.Size()
	return nil
}

func (rw *rotatingFileWriter) Write(p []byte) (int, error) {
	if rw.file == nil {
		return 0, os.ErrClosed
	}
	if rw.currBytes+int64(len(p)) > rw.maxBytes {
		_ = rw.rotate()
	}
	n, err := rw.file.Write(p)
	rw.currBytes += int64(n)
	return n, err
}

func (rw *rotatingFileWriter) rotate() error {
	if rw.file != nil {
		_ = rw.file.Close()
		rw.file = nil
	}

	// Shift backups: .2 -> .3, .1 -> .2, base -> .1
	for i := rw.maxBackups - 1; i >= 1; i-- {
		oldPath := fmt.Sprintf("%s.%d", rw.path, i)
		newPath := fmt.Sprintf("%s.%d", rw.path, i+1)
		_ = os.Rename(oldPath, newPath)
	}
	if rw.maxBackups > 0 {
		_ = os.Rename(rw.path, rw.path+".1")
	} else {
		_ = os.Remove(rw.path)
	}

	return rw.openExistingOrNew()
}

func (rw *rotatingFileWriter) Close() error {
	if rw.file != nil {
		err := rw.file.Close()
		rw.file = nil
		return err
	}
	return nil
}
