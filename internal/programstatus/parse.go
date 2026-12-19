package programstatus

import (
	"encoding/base64"
	"strings"
)

// IsQuery reports whether an OSC 7501 payload (what follows "7501;") is the
// query (ESC ] 7501 ; ? ST), with which a program asks whether the terminal
// takes reports.
func IsQuery(payload string) bool { return payload == "?" || strings.HasPrefix(payload, "?:") }

// Parse reads the payload of an OSC 7501 report, what follows "7501;", as
// key=value fields separated by colons, title and msg base64. It also takes
// a bare state word. It reports false for a query, a report it cannot read,
// and one for a record other than the root (one with an id), which herdrex
// does not keep. Unknown keys are ignored.
func Parse(payload string) (Report, bool) {
	payload = strings.TrimSpace(payload)
	if payload == "" || IsQuery(payload) {
		return Report{}, false
	}
	if !strings.Contains(payload, "=") {
		r := Report{State: State(payload)}
		return r, validState(r.State)
	}
	var r Report
	for _, f := range strings.Split(payload, ":") {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			return Report{}, false
		}
		switch k {
		case "state":
			r.State = State(v)
		case "kind":
			r.Kind = Kind(v)
		case "app":
			r.App = v
		case "title", "msg":
			b, err := base64.StdEncoding.DecodeString(v)
			if err != nil {
				return Report{}, false
			}
			if k == "title" {
				r.Title = string(b)
			} else {
				r.Message = string(b)
			}
		case "id":
			if v != "" {
				return Report{}, false
			}
		}
	}
	if !validState(r.State) {
		return Report{}, false
	}
	if r.Kind != KindNone && (r.State != StateBlocked || !validKind(r.Kind)) {
		return Report{}, false
	}
	if r.App != "" && validateApp(r.App) != nil {
		return Report{}, false
	}
	if validateText("title", r.Title, MaxTitleBytes) != nil || validateText("msg", r.Message, MaxMessageBytes) != nil {
		return Report{}, false
	}
	return r, true
}
