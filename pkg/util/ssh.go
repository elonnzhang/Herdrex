package util

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"strings"
	"sync"
	"time"
)

// ShellQuote quotes s for a POSIX shell.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// RemoteCommand is the command line that runs script with sh on a remote
// host, with args as $1, $2 and so on. ssh joins its arguments with spaces and
// hands them to the remote login shell, which may be fish or csh, whose
// quoting differs from sh's (fish reads \' and \\ inside single quotes, csh
// expands ! there). So unless script is plain words and there are no args,
// script and args go base64-encoded, as Herdr sends its own remote commands:
// the login shell sees only letters, digits and "$(|)", and sh decodes and
// evals the rest. That also keeps newlines, which some SSH relays drop, off
// the line.
func RemoteCommand(script string, args ...string) string {
	if len(args) == 0 && plainWords(script) {
		return "sh -c '" + script + "' sh"
	}
	var sb strings.Builder
	if len(args) > 0 {
		sb.WriteString("set --")
		for _, a := range args {
			sb.WriteByte(' ')
			sb.WriteString(ShellQuote(a))
		}
		sb.WriteByte('\n')
	}
	sb.WriteString(script)
	return `sh -c 'eval "$(printf %s ` + base64.StdEncoding.EncodeToString([]byte(sb.String())) + ` | base64 -d)"' sh`
}

// plainWords says whether s holds only bytes that every login shell takes
// literally inside single quotes.
func plainWords(s string) bool {
	for i := range len(s) {
		c := s[i]
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("_@%+=:,./ -", c) >= 0) {
			return false
		}
	}
	return true
}

// ErrLocked is returned by LockDir when another process holds the directory.
var ErrLocked = errors.New("directory is locked by another process")

// WaitForSocket waits until a Unix socket exists at path. It gives up when
// done closes, with *doneErr if that is set, or when ctx ends.
func WaitForSocket(ctx context.Context, path string, done <-chan struct{}, doneErr *error) error {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		info, err := os.Lstat(path)
		if err == nil && info.Mode()&os.ModeSocket != 0 {
			return nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		select {
		case <-done:
			if *doneErr == nil {
				return errors.New("SSH exited before creating the socket forward")
			}
			return *doneErr
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// TailWriter keeps the last 4 KiB written to it, and closes the channel
// Marker returns once the text it was made with has been written. The marker
// is looked for in the kept tail, which is longer than the marker, so one cut
// between two writes is still found. It is safe for concurrent use.
type TailWriter struct {
	mu     sync.Mutex
	buf    []byte
	want   []byte
	marker chan struct{}
	seen   bool
}

// NewTailWriter returns a TailWriter that watches for marker.
func NewTailWriter(marker string) *TailWriter {
	return &TailWriter{want: []byte(marker), marker: make(chan struct{})}
}

// Marker returns a channel that is closed once the marker has been written.
func (w *TailWriter) Marker() <-chan struct{} { return w.marker }

func (w *TailWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	if !w.seen && bytes.Contains(w.buf, w.want) {
		w.seen = true
		close(w.marker)
	}
	if over := len(w.buf) - max(4096, len(w.want)); over > 0 {
		w.buf = w.buf[over:]
	}
	return len(p), nil
}

// String returns what it kept.
func (w *TailWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return string(w.buf)
}
