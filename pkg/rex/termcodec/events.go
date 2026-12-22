package termcodec

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
)

// PasteEvent is the payload of a "paste" block.event.
type PasteEvent struct {
	Text string `json:"text"`
}

// FocusEvent is the payload of a "focus" block.event.
type FocusEvent struct {
	Action  string `json:"action,omitempty"`  // "in" or "out"
	Focused *bool  `json:"focused,omitempty"` // legacy boolean form
}

// IsFocused reports whether the focus event represents focus gaining.
func (f FocusEvent) IsFocused() bool {
	if f.Focused != nil {
		return *f.Focused
	}
	return f.Action == "in"
}

// ParseKeyEvent decodes the payload of a "key" block.event, accepting both the
// flat key object and the wrapped {"key": {...}} form.
func ParseKeyEvent(raw json.RawMessage) (KeyEvent, error) {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return KeyEvent{}, nil
	}
	var probe struct {
		Key json.RawMessage `json:"key"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return KeyEvent{}, rex.NewError(rex.CodeBadRequest, "invalid key event payload: "+err.Error(), 400)
	}
	if t := bytes.TrimSpace(probe.Key); len(t) > 0 && t[0] == '{' {
		raw = t
	}
	var ev KeyEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return KeyEvent{}, rex.NewError(rex.CodeBadRequest, "invalid key event payload: "+err.Error(), 400)
	}
	return ev, nil
}

// ParseMouseEvent decodes the payload of a "mouse" block.event, normalizing
// coordinate aliases (x/column/col, y/row) and buttons representations
// ([]string, map[string]bool, or "+"-delimited string).
func ParseMouseEvent(raw json.RawMessage) (MouseEvent, error) {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return MouseEvent{}, nil
	}
	var wire struct {
		Action  string          `json:"action"`
		Button  string          `json:"button"`
		Buttons json.RawMessage `json:"buttons"`
		Mods    string          `json:"mods"`
		X       *float64        `json:"x"`
		Column  *float64        `json:"column"`
		Col     *float64        `json:"col"`
		Y       *float64        `json:"y"`
		Row     *float64        `json:"row"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return MouseEvent{}, rex.NewError(rex.CodeBadRequest, "invalid mouse event payload: "+err.Error(), 400)
	}
	ev := MouseEvent{
		Action:  wire.Action,
		Button:  wire.Button,
		Buttons: parseHeldButtons(wire.Buttons),
		Mods:    wire.Mods,
		X:       pickCoord(wire.X, wire.Column, wire.Col),
		Y:       pickCoord(wire.Y, wire.Row, nil),
	}
	return ev, nil
}

// ParseWheelEvent decodes the payload of a "wheel" block.event, normalizing
// coordinate aliases (x/column/col, y/row).
func ParseWheelEvent(raw json.RawMessage) (WheelEvent, error) {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return WheelEvent{}, nil
	}
	var wire struct {
		X         *float64 `json:"x"`
		Column    *float64 `json:"column"`
		Col       *float64 `json:"col"`
		Y         *float64 `json:"y"`
		Row       *float64 `json:"row"`
		DeltaX    float64  `json:"delta_x"`
		DeltaY    float64  `json:"delta_y"`
		DeltaMode string   `json:"delta_mode"`
		Mods      string   `json:"mods"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return WheelEvent{}, rex.NewError(rex.CodeBadRequest, "invalid wheel event payload: "+err.Error(), 400)
	}
	return WheelEvent{
		X:         pickCoord(wire.X, wire.Column, wire.Col),
		Y:         pickCoord(wire.Y, wire.Row, nil),
		DeltaX:    wire.DeltaX,
		DeltaY:    wire.DeltaY,
		DeltaMode: wire.DeltaMode,
		Mods:      wire.Mods,
	}, nil
}

// ParsePasteEvent decodes the payload of a "paste" block.event.
func ParsePasteEvent(raw json.RawMessage) (PasteEvent, error) {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return PasteEvent{}, nil
	}
	var ev PasteEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return PasteEvent{}, rex.NewError(rex.CodeBadRequest, "invalid paste event payload: "+err.Error(), 400)
	}
	return ev, nil
}

// ParseFocusEvent decodes the payload of a "focus" block.event.
func ParseFocusEvent(raw json.RawMessage) (FocusEvent, error) {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return FocusEvent{}, nil
	}
	var ev FocusEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return FocusEvent{}, rex.NewError(rex.CodeBadRequest, "invalid focus event payload: "+err.Error(), 400)
	}
	return ev, nil
}

// EncodeBlockEvent decodes and encodes a Rex block.event ("key", "paste",
// "mouse", "wheel", or "focus") into PTY input bytes for a terminal with the
// given mouse and bracketed-paste modes. Focus events return (nil, nil).
func EncodeBlockEvent(ev api.Event, mode MouseMode, bracketedPaste bool) ([]byte, error) {
	switch ev.Type {
	case "paste":
		p, err := ParsePasteEvent(ev.Payload)
		if err != nil {
			return nil, err
		}
		if p.Text == "" {
			return nil, nil
		}
		return EncodePasteFor(p.Text, bracketedPaste), nil
	case "key":
		k, err := ParseKeyEvent(ev.Payload)
		if err != nil {
			return nil, err
		}
		return EncodeKey(k), nil
	case "mouse":
		m, err := ParseMouseEvent(ev.Payload)
		if err != nil {
			return nil, err
		}
		return mode.Encode(EncodeMouse(m)), nil
	case "wheel":
		w, err := ParseWheelEvent(ev.Payload)
		if err != nil {
			return nil, err
		}
		seq, err := EncodeWheel(w)
		if err != nil || len(seq) == 0 {
			return nil, err
		}
		return mode.Encode(seq), nil
	case "focus":
		return nil, nil
	default:
		return nil, rex.NewError(rex.CodeBadRequest, fmt.Sprintf("unsupported block event type %q", ev.Type), 400)
	}
}

func pickCoord(a, b, c *float64) int {
	if a != nil {
		return int(*a)
	}
	if b != nil {
		return int(*b)
	}
	if c != nil {
		return int(*c)
	}
	return 0
}

func parseHeldButtons(raw json.RawMessage) []string {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || string(t) == "null" {
		return nil
	}
	switch t[0] {
	case '{':
		var m map[string]bool
		if json.Unmarshal(t, &m) == nil {
			var out []string
			for _, name := range []string{"left", "middle", "right"} {
				if m[name] {
					out = append(out, name)
				}
			}
			return out
		}
	case '[':
		var list []string
		if json.Unmarshal(t, &list) == nil {
			return list
		}
	case '"':
		var s string
		if json.Unmarshal(t, &s) == nil && s != "" {
			var out []string
			for _, name := range []string{"left", "middle", "right"} {
				if strings.Contains(s, name) {
					out = append(out, name)
				}
			}
			return out
		}
	}
	return nil
}
