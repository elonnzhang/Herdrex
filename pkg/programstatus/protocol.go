// Package programstatus encodes and emits Rex OSC 7501 Program Status
// sequences for foreground herdrex processes.
package programstatus

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// AppName identifies herdrex in OSC 7501 reports.
	AppName = "herdrex"

	// MaxAppBytes is the maximum byte length for the app field.
	MaxAppBytes = 32
	// MaxTitleBytes is the maximum raw UTF-8 byte length for the title field.
	MaxTitleBytes = 192
	// MaxMessageBytes is the maximum raw UTF-8 byte length for the msg field.
	MaxMessageBytes = 2048
)

// State is the lifecycle state reported via OSC 7501.
type State string

const (
	StateIdle    State = "idle"
	StateWorking State = "working"
	StateDone    State = "done"
	StateBlocked State = "blocked"
	StateError   State = "error"
	StateClear   State = "clear"
)

// Kind refines StateBlocked in OSC 7501.
type Kind string

const (
	KindNone       Kind = ""
	KindPermission Kind = "permission"
	KindQuestion   Kind = "question"
	KindAuth       Kind = "auth"
)

// Report is one OSC 7501 program status payload.
type Report struct {
	State   State
	Kind    Kind
	App     string
	Title   string
	Message string
}

// Encode validates r and formats it as an OSC 7501 escape sequence terminated
// by ST (\x1b\\), with no trailing newline.
func Encode(r Report) (string, error) {
	if !validState(r.State) {
		return "", fmt.Errorf("programstatus: invalid state %q", r.State)
	}
	if r.Kind != KindNone {
		if r.State != StateBlocked {
			return "", fmt.Errorf("programstatus: kind %q is only valid for blocked state", r.Kind)
		}
		if !validKind(r.Kind) {
			return "", fmt.Errorf("programstatus: invalid kind %q", r.Kind)
		}
	}
	if r.App != "" {
		if err := validateApp(r.App); err != nil {
			return "", err
		}
	}
	if r.State == StateClear {
		if r.Title != "" || r.Message != "" {
			return "", errors.New("programstatus: clear state must not include title or msg")
		}
		var b strings.Builder
		b.WriteString("\x1b]7501;state=clear")
		if r.App != "" {
			b.WriteString(":app=")
			b.WriteString(r.App)
		}
		b.WriteString("\x1b\\")
		return b.String(), nil
	}
	if r.Title != "" {
		if err := validateText("title", r.Title, MaxTitleBytes); err != nil {
			return "", err
		}
	}
	if r.Message != "" {
		if err := validateText("msg", r.Message, MaxMessageBytes); err != nil {
			return "", err
		}
	}

	var b strings.Builder
	b.WriteString("\x1b]7501;state=")
	b.WriteString(string(r.State))
	if r.Kind != KindNone {
		b.WriteString(":kind=")
		b.WriteString(string(r.Kind))
	}
	if r.App != "" {
		b.WriteString(":app=")
		b.WriteString(r.App)
	}
	if r.Title != "" {
		b.WriteString(":title=")
		b.WriteString(base64.StdEncoding.EncodeToString([]byte(r.Title)))
	}
	if r.Message != "" {
		b.WriteString(":msg=")
		b.WriteString(base64.StdEncoding.EncodeToString([]byte(r.Message)))
	}
	b.WriteString("\x1b\\")
	return b.String(), nil
}

func validState(s State) bool {
	switch s {
	case StateIdle, StateWorking, StateDone, StateBlocked, StateError, StateClear:
		return true
	}
	return false
}

func validKind(k Kind) bool {
	switch k {
	case KindPermission, KindQuestion, KindAuth:
		return true
	}
	return false
}

func validateApp(app string) error {
	if len(app) > MaxAppBytes {
		return fmt.Errorf("programstatus: app exceeds %d bytes", MaxAppBytes)
	}
	for i := 0; i < len(app); i++ {
		c := app[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '.' || c == '+' || c == '-' {
			continue
		}
		return fmt.Errorf("programstatus: invalid app character %q", c)
	}
	return nil
}

func validateText(field, text string, limit int) error {
	if !utf8.ValidString(text) {
		return fmt.Errorf("programstatus: %s must be valid UTF-8", field)
	}
	if len(text) > limit {
		return fmt.Errorf("programstatus: %s exceeds %d bytes", field, limit)
	}
	for _, r := range text {
		if unicode.IsControl(r) {
			return fmt.Errorf("programstatus: %s must not contain control characters", field)
		}
	}
	return nil
}
