package viewer

import (
	"encoding/json"
	"fmt"
	"slices"
)

// ErrBadRequest is a validation error for a viewer action (HTTP 400 / bad_request).
type ErrBadRequest struct{ Reason string }

func (e *ErrBadRequest) Error() string { return e.Reason }

// ErrConflict is a state conflict error for a viewer action (HTTP 409 / conflict).
type ErrConflict struct{ Reason string }

func (e *ErrConflict) Error() string { return e.Reason }

// ShortcutAction is one entry of the viewer's shortcuts result, matching Rex
// 1.1.0-preview.4's com.superlogical.viewer.shortcuts output.
type ShortcutAction struct {
	Method      string   `json:"method"`
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	Keys        []string `json:"keys,omitempty"`
}

// ShortcutsResult is the result of com.superlogical.viewer.shortcuts.
type ShortcutsResult struct {
	Actions []ShortcutAction `json:"actions"`
}

var validViews = []string{viewImage, viewTable, viewJSON, viewArchive, viewFolder, viewText, viewHex, viewInfo}

// ValidateView checks a show_view argument as Rex 1.1.0-preview.4 does.
func ValidateView(view string) error {
	if view == "" {
		return &ErrBadRequest{Reason: "input: validating: view is empty"}
	}
	if !slices.Contains(validViews, view) {
		return &ErrBadRequest{Reason: fmt.Sprintf("input: validating: there is no view %q: use one of image, table, json, archive, folder, text, hex, info", view)}
	}
	return nil
}

// ValidateFilterText checks a filter text argument as Rex 1.1.0-preview.4 does.
func ValidateFilterText(text string) error {
	if text == "" {
		return &ErrBadRequest{Reason: "input: validating: text is empty"}
	}
	return nil
}

// actionCatalog lists every viewer action in Rex 1.1.0-preview.4's canonical
// shortcuts order.
var actionCatalog = []ShortcutAction{
	{Method: "select_next", Title: "Next File", Description: "Show the next file in the list.", Keys: []string{"]"}},
	{Method: "select_previous", Title: "Previous File", Description: "Show the previous file in the list.", Keys: []string{"["}},
	{Method: "select_first", Title: "First File", Description: "Show the first file in the list.", Keys: []string{"{"}},
	{Method: "select_last", Title: "Last File", Description: "Show the last file in the list.", Keys: []string{"}"}},
	{Method: "toggle_navigator", Title: "Toggle File List", Description: "Show or hide the list of files.", Keys: []string{"n"}},
	{Method: "clear_filter", Title: "Clear Filter", Description: "Show the whole list again.", Keys: []string{"esc"}},
	{Method: "filter", Title: "Filter List", Description: "Show only the names that contain some text.", Keys: []string{"/"}},
	{Method: "open_entry", Title: "Go Inside", Description: "Show a file in this archive or folder.", Keys: []string{"enter"}},
	{Method: "go_parent", Title: "Go Back Out", Description: "Show the archive or folder that this file is in.", Keys: []string{"backspace"}},
	{Method: "next_view", Title: "Next View", Description: "Show this file in the next view.", Keys: []string{"tab"}},
	{Method: "previous_view", Title: "Previous View", Description: "Show this file in the previous view.", Keys: []string{"shift+tab", "ctrl+shift+tab"}},
	{Method: "show_view", Title: "Show View", Description: "Show this file in another view."},
	{Method: "toggle_hex", Title: "Toggle Hex", Description: "Show this file as hex, or go back to the last view.", Keys: []string{"x"}},
	{Method: "toggle_inspector", Title: "Toggle Details", Description: "Show or hide the details of this file.", Keys: []string{"i"}},
	{Method: "toggle_wrap", Title: "Toggle Line Wrapping", Description: "Turn line wrapping on or off.", Keys: []string{"w"}},
	{Method: "toggle_line_numbers", Title: "Toggle Line Numbers", Description: "Show or hide the line numbers.", Keys: []string{"#"}},
	{Method: "toggle_header", Title: "Toggle Table Header", Description: "Use the first row of a table as the header, or as data.", Keys: []string{"t"}},
	{Method: "scroll_down", Title: "Scroll Down", Description: "Scroll down one row.", Keys: []string{"j", "down"}},
	{Method: "scroll_up", Title: "Scroll Up", Description: "Scroll up one row.", Keys: []string{"k", "up"}},
	{Method: "page_down", Title: "Page Down", Description: "Scroll down one page.", Keys: []string{"pgdown", "space", "ctrl+f", "ctrl+F"}},
	{Method: "page_up", Title: "Page Up", Description: "Scroll up one page.", Keys: []string{"pgup", "b", "ctrl+b", "ctrl+B"}},
	{Method: "half_page_down", Title: "Half Page Down", Description: "Scroll down half a page.", Keys: []string{"ctrl+d", "ctrl+D"}},
	{Method: "half_page_up", Title: "Half Page Up", Description: "Scroll up half a page.", Keys: []string{"ctrl+u", "ctrl+U"}},
	{Method: "scroll_to_top", Title: "Go to Start", Description: "Go to the start of the file.", Keys: []string{"g", "home"}},
	{Method: "scroll_to_bottom", Title: "Go to End", Description: "Go to the end of the file.", Keys: []string{"G", "end"}},
	{Method: "scroll_left", Title: "Scroll Left", Description: "Scroll half the width of the pane to the left.", Keys: []string{"h", "left"}},
	{Method: "scroll_right", Title: "Scroll Right", Description: "Scroll half the width of the pane to the right.", Keys: []string{"l", "right"}},
	{Method: "reload", Title: "Reload File", Description: "Read this file again.", Keys: []string{"R"}},
	{Method: "close", Title: "Close Viewer", Description: "Close the viewer.", Keys: []string{"q", "esc"}},
	{Method: "shortcuts", Title: "Keyboard Shortcuts", Description: "List what a person can do in the block now, and the keys for it.", Keys: []string{"?"}},
}

func (v *Viewer) currentViewLocked(d *doc) string {
	if len(v.items) == 0 {
		return ""
	}
	if v.forcedInfo {
		return viewInfo
	}
	if len(d.views) == 0 {
		return viewText
	}
	return d.views[min(v.view, len(d.views)-1)]
}

func (v *Viewer) applicableLocked(method string) bool {
	if method == "close" || method == "shortcuts" {
		return true
	}
	if len(v.items) == 0 {
		return false
	}
	b := v.base()
	inList := listing(b)
	hasList := inList || len(v.items) > 1
	d := v.shown()
	curView := v.currentViewLocked(d)

	switch method {
	case "select_next", "select_previous", "select_first", "select_last", "toggle_navigator", "filter":
		return hasList
	case "clear_filter":
		return hasList && v.filter != ""
	case "open_entry":
		if !inList {
			return false
		}
		if e, ok := v.selected(b); ok {
			return e.dir && b.mime == "inode/directory"
		}
		return len(v.entries(b)) > 0
	case "go_parent":
		return inList && (v.sel >= 0 || v.pinPath != "" || len(v.stack) > 0)
	case "toggle_hex":
		return indexOf(d.views, viewHex) >= 0
	case "toggle_wrap", "toggle_line_numbers":
		return d.err == nil && (curView == viewText || curView == viewJSON)
	case "toggle_header":
		return d.err == nil && curView == viewTable
	case "next_view", "previous_view", "show_view", "toggle_inspector", "reload",
		"scroll_down", "scroll_up", "page_down", "page_up", "half_page_down", "half_page_up",
		"scroll_to_top", "scroll_to_bottom", "scroll_left", "scroll_right":
		return true
	default:
		return false
	}
}

// Shortcuts returns the actions that currently apply to v.
func (v *Viewer) Shortcuts() []ShortcutAction {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.shortcutsLocked()
}

func (v *Viewer) shortcutsLocked() []ShortcutAction {
	out := make([]ShortcutAction, 0, len(actionCatalog))
	for _, a := range actionCatalog {
		if v.applicableLocked(a.Method) {
			cp := a
			if len(a.Keys) > 0 {
				cp.Keys = slices.Clone(a.Keys)
			}
			out = append(out, cp)
		}
	}
	return out
}

// Do runs one of Rex 1.1.0-preview.4's 30 viewer methods on v. It returns
// the JSON-encodable result (nil for {}), whether the viewer should close,
// and any validation (*ErrBadRequest) or state (*ErrConflict) error.
func (v *Viewer) Do(method string, args json.RawMessage) (result any, closeViewer bool, err error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	// Validate inputs before checking applicability, matching preview.4.
	var viewArg, filterText string
	switch method {
	case "show_view":
		var p struct {
			View string `json:"view"`
		}
		if len(args) > 0 {
			if err := json.Unmarshal(args, &p); err != nil {
				return nil, false, &ErrBadRequest{Reason: "decoding input: " + err.Error()}
			}
		}
		if err := ValidateView(p.View); err != nil {
			return nil, false, err
		}
		viewArg = p.View
	case "filter":
		var p struct {
			Text *string `json:"text"`
		}
		if len(args) > 0 {
			if err := json.Unmarshal(args, &p); err != nil {
				return nil, false, &ErrBadRequest{Reason: "decoding input: " + err.Error()}
			}
		}
		if p.Text == nil {
			return nil, false, &ErrBadRequest{Reason: `validating input: validating root: required: missing properties: ["text"]`}
		}
		if err := ValidateFilterText(*p.Text); err != nil {
			return nil, false, err
		}
		filterText = *p.Text
	}

	if !v.applicableLocked(method) {
		return nil, false, &ErrConflict{Reason: fmt.Sprintf("conflict: action %q does not apply now", method)}
	}

	b := v.base()
	inList := len(v.items) > 0 && listing(b)
	d := v.shown()
	bodyH := v.height
	if bodyH <= 0 {
		bodyH = 22
	}
	contentW := v.width
	if contentW <= 0 {
		contentW = 80
	}
	page := max(bodyH-1, 1)
	halfPage := max(bodyH/2, 1)
	halfWidth := max(contentW/2, 1)

	switch method {
	case "close":
		return nil, true, nil
	case "shortcuts":
		return ShortcutsResult{Actions: v.shortcutsLocked()}, false, nil
	case "select_next":
		if inList {
			es := v.entries(b)
			if len(es) == 0 || v.sel >= len(es)-1 {
				return nil, false, &ErrConflict{Reason: "This is the last item."}
			}
			v.sel++
			v.pinPath = ""
			v.view, v.forcedInfo, v.top, v.left = 0, false, 0, 0
			return nil, false, nil
		}
		ids := v.itemIndices()
		i := nextIn(ids, v.index)
		if i < 0 {
			return nil, false, &ErrConflict{Reason: "This is the last item."}
		}
		v.index = i
		v.resetView()
	case "select_previous":
		if inList {
			if v.sel <= 0 {
				return nil, false, &ErrConflict{Reason: "This is the first item."}
			}
			v.sel--
			v.pinPath = ""
			v.view, v.forcedInfo, v.top, v.left = 0, false, 0, 0
			return nil, false, nil
		}
		ids := v.itemIndices()
		i := prevIn(ids, v.index)
		if i < 0 {
			return nil, false, &ErrConflict{Reason: "This is the first item."}
		}
		v.index = i
		v.resetView()
	case "select_first":
		if inList {
			if len(v.entries(b)) > 0 {
				v.sel, v.pinPath = 0, ""
				v.view, v.forcedInfo, v.top, v.left = 0, false, 0, 0
			}
			return nil, false, nil
		}
		if ids := v.itemIndices(); len(ids) > 0 && v.index != ids[0] {
			v.index = ids[0]
			v.resetView()
		}
	case "select_last":
		if inList {
			if es := v.entries(b); len(es) > 0 {
				v.sel, v.pinPath = len(es)-1, ""
				v.view, v.forcedInfo, v.top, v.left = 0, false, 0, 0
			}
			return nil, false, nil
		}
		if ids := v.itemIndices(); len(ids) > 0 && v.index != ids[len(ids)-1] {
			v.index = ids[len(ids)-1]
			v.resetView()
		}
	case "toggle_navigator":
		v.list = !v.list
	case "filter":
		v.setFilter(b, filterText)
		v.typing = false
		v.list = true
	case "clear_filter":
		v.setFilter(b, "")
		v.typing = false
	case "open_entry":
		if e, ok := v.selected(b); ok {
			if e.dir && b.mime == "inode/directory" {
				v.stack = append(v.stack, v.entryDoc(b, e))
				v.filter = ""
				v.sel, v.pinPath, v.view, v.forcedInfo, v.top, v.left = -1, "", 0, false, 0, 0
			}
		} else if es := v.entries(b); len(es) > 0 {
			v.sel, v.pinPath, v.view, v.forcedInfo, v.top, v.left = 0, "", 0, false, 0, 0
		}
	case "go_parent":
		switch {
		case v.sel >= 0 || v.pinPath != "":
			v.sel, v.pinPath, v.view, v.forcedInfo, v.top, v.left = -1, "", 0, false, 0, 0
		case len(v.stack) > 0:
			v.stack = v.stack[:len(v.stack)-1]
			v.filter, v.sel, v.pinPath, v.view, v.forcedInfo, v.top, v.left = "", -1, "", 0, false, 0, 0
		}
	case "next_view":
		v.forcedInfo = false
		v.view = (v.view + 1) % len(d.views)
		v.top, v.left = 0, 0
	case "previous_view":
		v.forcedInfo = false
		v.view = (v.view + len(d.views) - 1) % len(d.views)
		v.top, v.left = 0, 0
	case "show_view":
		if i := indexOf(d.views, viewArg); i >= 0 {
			v.forcedInfo = false
			v.view = i
			v.top, v.left = 0, 0
		} else if viewArg == viewInfo {
			v.forcedInfo = true
			v.top, v.left = 0, 0
		} else {
			return nil, false, &ErrConflict{Reason: fmt.Sprintf("The %s view cannot show this file.", viewArg)}
		}
	case "toggle_hex":
		hi := indexOf(d.views, viewHex)
		if !v.forcedInfo && v.view == hi {
			v.view = v.prevView
			if v.view < 0 || v.view >= len(d.views) || v.view == hi {
				v.view = 0
			}
		} else {
			if !v.forcedInfo {
				v.prevView = v.view
			}
			v.forcedInfo = false
			v.view = hi
		}
		v.top, v.left = 0, 0
	case "toggle_inspector":
		v.details = !v.details
	case "toggle_wrap":
		v.wrap = !v.wrap
		v.top = 0
		if v.wrap {
			v.left = 0
		}
	case "toggle_line_numbers":
		v.numbers = !v.numbers
	case "toggle_header":
		v.header = !v.header
	case "scroll_down":
		v.top++
	case "scroll_up":
		v.top = max(v.top-1, 0)
	case "page_down":
		v.top += page
	case "page_up":
		v.top = max(v.top-page, 0)
	case "half_page_down":
		v.top += halfPage
	case "half_page_up":
		v.top = max(v.top-halfPage, 0)
	case "scroll_to_top":
		v.top = 0
	case "scroll_to_bottom":
		v.top = 1 << 30
	case "scroll_left":
		v.left = max(v.left-halfWidth, 0)
	case "scroll_right":
		v.left += halfWidth
	case "reload":
		delete(v.docs, v.index)
		v.stack, v.sel, v.pinPath, v.forcedInfo, v.top, v.left = nil, -1, "", false, 0, 0
	}
	return nil, false, nil
}
