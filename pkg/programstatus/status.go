package programstatus

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// Reporter writes deduplicated OSC 7501 status sequences for one foreground
// process. A nil or disabled Reporter is a safe no-op.
type Reporter struct {
	mu      sync.Mutex
	out     io.Writer
	enabled bool
	app     string
	title   string
	lastSeq string
	active  bool
}

// NewReporter returns a Reporter writing to os.Stderr when os.Stderr is a
// real terminal and TERM is not "dumb".
func NewReporter(title string) *Reporter {
	enabled := os.Getenv("TERM") != "dumb" && isTTY(os.Stderr)
	return &Reporter{
		out:     os.Stderr,
		enabled: enabled,
		app:     AppName,
		title:   sanitizeText(title, MaxTitleBytes),
	}
}

// NewReporterForWriter returns a Reporter writing to w (enabled when w != nil),
// intended for tests.
func NewReporterForWriter(w io.Writer, title string) *Reporter {
	return &Reporter{
		out:     w,
		enabled: w != nil,
		app:     AppName,
		title:   sanitizeText(title, MaxTitleBytes),
	}
}

// SetApp updates the app identifier included on subsequent reports when app is
// empty or a valid OSC 7501 app name. Invalid names are ignored.
func (r *Reporter) SetApp(app string) {
	if r == nil {
		return
	}
	if app != "" && validateApp(app) != nil {
		return
	}
	r.mu.Lock()
	r.app = app
	r.mu.Unlock()
}

// SetTitle updates the title included on subsequent non-clear reports.
func (r *Reporter) SetTitle(title string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.title = sanitizeText(title, MaxTitleBytes)
	r.mu.Unlock()
}

// Report emits state with an optional message, deduplicating identical
// consecutive sequences.
func (r *Reporter) Report(state State, message string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.enabled || r.out == nil {
		return
	}
	if state == StateClear {
		r.clearLocked()
		return
	}
	rep := Report{
		State:   state,
		App:     r.app,
		Title:   r.title,
		Message: sanitizeText(message, MaxMessageBytes),
	}
	seq, err := Encode(rep)
	if err != nil {
		return
	}
	if seq == r.lastSeq {
		return
	}
	_, _ = io.WriteString(r.out, seq)
	r.lastSeq = seq
	r.active = true
}

// Clear clears any active program status.
func (r *Reporter) Clear() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clearLocked()
}

func (r *Reporter) clearLocked() {
	if !r.enabled || r.out == nil || !r.active {
		return
	}
	seq, err := Encode(Report{State: StateClear, App: r.app})
	if err != nil {
		return
	}
	_, _ = io.WriteString(r.out, seq)
	r.lastSeq = seq
	r.active = false
}

// Finish emits the terminal lifecycle state: StateError for any non-cancel
// error (including cleanup errors during Ctrl+C), StateIdle when interrupted
// cleanly by a signal (e.g. Ctrl+C / SIGTERM), or StateClear on a clean return.
func (r *Reporter) Finish(err error, interrupted bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.enabled || r.out == nil {
		return
	}
	switch {
	case err != nil && (!interrupted || !errors.Is(err, context.Canceled)):
		rep := Report{
			State:   StateError,
			App:     r.app,
			Title:   r.title,
			Message: sanitizeText(err.Error(), MaxMessageBytes),
		}
		if seq, encErr := Encode(rep); encErr == nil && seq != r.lastSeq {
			_, _ = io.WriteString(r.out, seq)
			r.lastSeq = seq
		}
		r.active = false
	case interrupted:
		rep := Report{
			State: StateIdle,
			App:   r.app,
			Title: r.title,
		}
		if seq, encErr := Encode(rep); encErr == nil && seq != r.lastSeq {
			_, _ = io.WriteString(r.out, seq)
			r.lastSeq = seq
		}
		r.active = false
	default:
		r.clearLocked()
	}
}

// sanitizeText turns arbitrary UTF-8 (including multi-line errors) into a
// valid single-line OSC 7501 field no longer than limit bytes.
func sanitizeText(text string, limit int) string {
	if text == "" || limit <= 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(text), limit))
	prevSpace := true
	for i := 0; i < len(text); {
		ch, size := utf8.DecodeRuneInString(text[i:])
		i += size
		if ch == utf8.RuneError && size == 1 {
			continue
		}
		if unicode.IsControl(ch) || unicode.IsSpace(ch) {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		b.WriteRune(ch)
		prevSpace = false
	}
	s := strings.TrimSpace(b.String())
	if len(s) <= limit {
		return s
	}
	n := 0
	for i := range s {
		if i > limit {
			break
		}
		n = i
	}
	return strings.TrimSpace(s[:n])
}
