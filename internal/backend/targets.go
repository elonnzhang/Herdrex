package backend

import (
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
)

// ParseTargetKinds reads the kinds of a target.resolve or target.complete
// request: sessions, windows, blocks or clients, each once, and clients alone.
func ParseTargetKinds(v any) ([]string, error) {
	raw, _ := v.([]any)
	if len(raw) == 0 {
		return nil, badRequest("target requests require at least one kind")
	}
	out := make([]string, 0, len(raw))
	for i, k := range raw {
		s, _ := k.(string)
		switch s {
		case "session", "window", "block", "client":
		default:
			return nil, badRequest("target requests support sessions, windows, blocks, and clients only")
		}
		if slices.Contains(out, s) {
			return nil, badRequest(fmt.Sprintf("kinds[%d] duplicates %q", i, s))
		}
		out = append(out, s)
	}
	if slices.Contains(out, "client") && len(out) > 1 {
		return nil, badRequest("client targets cannot be resolved together with sessions, windows, or blocks")
	}
	return out, nil
}

// ValidateTargetScope returns the scope of a target request. The scope must be
// an object without control characters. Session requests take none, and only
// block requests take a window.
func ValidateTargetScope(p P, kinds []string) (P, error) {
	rawScope, present := p["scope"]
	hasScope := present && rawScope != nil
	var sc P
	if hasScope {
		m, ok := rawScope.(map[string]any)
		if !ok {
			return nil, badRequest("scope must be an object")
		}
		sc = P(m)
	}
	if hasScope && slices.Contains(kinds, "session") {
		return nil, badRequest("session target requests do not accept a scope")
	}
	if sc.Str("window") != "" && (len(kinds) != 1 || kinds[0] != "block") {
		k := kinds[0]
		if k == "block" && len(kinds) > 1 {
			k = kinds[1]
		}
		return nil, badRequest(k + " target requests do not accept a window scope")
	}
	for _, key := range []string{"session", "window"} {
		if HasControlRune(sc.Str(key)) {
			return nil, badRequest(fmt.Sprintf("scope.%s: target %q contains a control character", key, sc.Str(key)))
		}
	}
	return sc, nil
}

// CanonicalFullID reads q as a full Rex id, kind:uuid, and returns the kind
// and the id in canonical form, or empty strings when q is not one.
func CanonicalFullID(q string) (kind, canonical string) {
	prefix, rest, ok := strings.Cut(q, ":")
	if !ok {
		return "", ""
	}
	switch strings.ToLower(prefix) {
	case "session", "window", "block", "client":
		u, err := uuid.Parse(rest)
		if err != nil {
			return "", ""
		}
		k := strings.ToLower(prefix)
		return k, k + ":" + u.String()
	}
	return "", ""
}

// IsHexStr reports whether s is a non-empty run of hex digits.
func IsHexStr(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

// ShortID6 is the last six hex digits of an id, in lower case.
func ShortID6(id string) string {
	h := strings.ReplaceAll(id, "-", "")
	if len(h) < 6 {
		return h
	}
	return strings.ToLower(h[len(h)-6:])
}

// HasControlRune reports whether s holds a C0 control character or DEL.
func HasControlRune(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}
