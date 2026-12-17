package bridge

import (
	"context"
	"os"
	"os/user"
	"strings"

	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
	"github.com/elonnzhang/herdrex/pkg/rex"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

func (b *Bridge) pane(ctx context.Context, id string) (jsonapi.Pane, error) {
	var r struct {
		Pane jsonapi.Pane `json:"pane"`
	}
	err := b.call(ctx, "pane.get", map[string]any{"pane_id": id}, &r)
	return r.Pane, err
}

func (b *Bridge) paneSize(ctx context.Context, id string) (cols, rows int) {
	s, err := b.fresh(ctx)
	if err != nil {
		return 80, 24
	}
	for _, l := range s.Layouts {
		for _, x := range l.Panes {
			if x.PaneID == id {
				return x.Rect.Width, x.Rect.Height
			}
		}
	}
	return 80, 24
}

func hBlockMethod(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sid := p.str("session_id")
	if sid != "" {
		if _, err := b.herdrID(sid, "session"); err != nil {
			return nil, err
		}
	}
	blockID := p.str("block_id")
	pane, err := b.herdrID(blockID, "block")
	if err != nil {
		return nil, err
	}
	if sid != "" {
		if _, err := b.checkBlockInSession(ctx, sid, blockID, pane); err != nil {
			return nil, err
		}
	}
	args := p.obj("args")
	switch strings.TrimPrefix(p.str("method"), rex.TerminalCreator+".") {
	case "format":
		return b.termFormat(ctx, p.str("block_id"), pane, args)
	case "blob_read":
		return b.termBlobRead(b.blobs, p.str("block_id"), args)
	case "clipboard_read":
		return b.termBlobRead(b.clipboards, p.str("block_id"), args)
	case "download_begin":
		return b.downloadBegin(ctx, c, p, pane)
	case "list_dir":
		return b.listDir(ctx, pane, args)
	case "program_resume_records":
		return map[string]any{"records": []any{}}, nil
	case "modes":
		return nil, rex.NewError(rex.CodeNotSupported, "Herdr does not expose terminal DEC/ANSI mode flags", 400)
	case "input_mode":
		return nil, rex.NewError(rex.CodeNotSupported, "Herdr does not expose terminal input mode details", 400)
	case "write":
		data := args.str("data")
		b.unscroll(ctx, pane)
		if text, ok := pasted(data); ok {
			return map[string]any{"bytes_written": len(data)}, b.pasteInput(ctx, pane, data, text)
		}
		err := b.call(ctx, "pane.send_text", map[string]any{"pane_id": pane, "text": data}, nil)
		return map[string]any{"bytes_written": len(data)}, err
	case "title":
		x, err := b.pane(ctx, pane)
		return map[string]any{"title": x.TerminalTitle}, err
	case "pwd":
		x, err := b.pane(ctx, pane)
		if err != nil {
			return nil, err
		}
		if d := pwdOf(x); d != "" {
			return map[string]any{"pwd": pwdURL(d)}, nil
		}
		return map[string]any{}, nil
	case "size":
		return termSize(ctx, b, p.str("block_id"), pane)
	case "resize":
		return termResize(ctx, b, c, p.str("session_id"), p.str("block_id"), pane, args)
	case "clear", "reset": // Herdr cannot reset its emulator; clearing is the nearest it has
		if err := b.call(ctx, "pane.clear", map[string]any{"pane_id": pane}, nil); err != nil {
			return nil, err
		}
		if h := b.hub(pane); h != nil { // pane.clear erases Herdr's history
			h.dropHistory()
		}
		return nil, nil
	case "set_theme": // Herdr keeps its own colors; streams relay the theme
		block := p.str("block_id")
		b.mu.Lock()
		b.themes[block] = args
		b.mu.Unlock()
		if h := b.hub(pane); h != nil {
			h.sendTheme(args)
		}
		return map[string]any{}, nil
	case "process":
		return termProcess(ctx, b, pane)
	case "upload_begin":
		return b.uploadBegin(ctx, c, p, pane)
	case "program_status":
		x, err := b.pane(ctx, pane)
		if err != nil {
			return nil, err
		}
		records := []any{}
		if rec := b.statusRecord(x); rec != nil {
			records = append(records, rec)
		}
		return map[string]any{"records": records}, nil
	case "ports":
		// Herdr does not report listening ports; Rex's answer for a terminal
		// whose server cannot list them.
		return map[string]any{"status": "unsupported", "ports": []any{}, "processes": []any{}}, nil
	}
	return nil, rex.NewError("method_not_found", "block method not supported: "+p.str("method"), 404)
}

// terminalMethods are the block methods also served as top-level methods.
var terminalMethods = []string{
	"format", "write", "title", "pwd", "size", "resize", "set_theme",
	"process", "program_status", "clear", "reset", "upload_begin", "ports",
	"blob_read", "clipboard_read", "download_begin", "list_dir",
	"program_resume_records", "modes", "input_mode",
}

func (b *Bridge) termFormat(ctx context.Context, blockID, pane string, args P) (any, error) {
	reqFmt := args.str("format")
	herdrFmt := "text"
	switch reqFmt {
	case "", "text":
		herdrFmt = "text"
	case "vt", "html":
		herdrFmt = "ansi"
	default:
		return nil, rex.NewError(rex.CodeBadRequest, "unsupported format "+reqFmt, 400)
	}
	maxBytes, hasMaxBytes, err := intArg(args, "max_bytes")
	if err != nil {
		return nil, err
	}
	if maxBytes < 0 {
		return nil, rex.NewError(rex.CodeBadRequest, "max_bytes must not be negative", 400)
	}
	if maxBytes > maxBlobReadBytes {
		maxBytes = maxBlobReadBytes
	}

	src := "recent"
	var lines uint32 = 1000
	if unwrap, _ := args["unwrap"].(bool); unwrap {
		src = "recent_unwrapped"
	}
	if sb, ok := args["scrollback"].(bool); ok && !sb {
		src, lines = "visible", 0
	}
	if area := args.str("area"); area == "screen" || area == "visible" {
		src, lines = "visible", 0
	}

	r, err := b.H.PaneRead(ctx, jsonapi.PaneReadParams{
		PaneID: pane,
		Source: src,
		Format: herdrFmt,
		Lines:  lines,
	})
	if err != nil {
		return nil, err
	}
	content := strings.ToValidUTF8(r.Text, "\uFFFD")
	if trim, _ := args["trim"].(bool); trim {
		content = trimTrailingSpaces(content)
	}
	if reqFmt == "html" {
		content = ansiToHTML(content)
	}

	if hasMaxBytes && maxBytes > 0 {
		chunk := cutJSONString(content, maxBytes)
		eof := len(chunk) >= len(content)
		out := map[string]any{
			"content": chunk,
			"eof":     eof,
		}
		if len(content) > 0 {
			out["total"] = len(content)
		}
		if !eof {
			id, ok := b.blobs.put(blockID, content)
			if !ok {
				return nil, rex.NewError(rex.CodeTooLarge, "formatted output exceeds blob store limit", 413)
			}
			out["id"] = id
		}
		return out, nil
	}
	return map[string]any{"content": content}, nil
}

func (b *Bridge) termBlobRead(store *blobStore, blockID string, args P) (any, error) {
	id, _, err := intArg(args, "id")
	if err != nil {
		return nil, err
	}
	offset, _, err := intArg(args, "offset")
	if err != nil {
		return nil, err
	}
	maxBytes, _, err := intArg(args, "max_bytes")
	if err != nil {
		return nil, err
	}
	resolvedID, data, total, eof, err := store.read(blockID, id, offset, maxBytes)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"id":    resolvedID,
		"data":  data,
		"total": total,
		"eof":   eof,
	}, nil
}

// terminalMethod serves com.superlogical.terminal.<m> with either Rex's
// nested args or the legacy bridge's flat arguments.
func terminalMethod(m string) handler {
	return func(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
		var args map[string]any
		if raw, wrapped := p["args"]; wrapped {
			if raw != nil {
				var valid bool
				args, valid = raw.(map[string]any)
				if !valid {
					return nil, rex.NewError(rex.CodeBadRequest, "args must be an object", 400)
				}
			}
		} else {
			args = make(map[string]any, len(p))
			for key, value := range p {
				if key != "session_id" && key != "block_id" {
					args[key] = value
				}
			}
		}
		return hBlockMethod(ctx, b, c, P{
			"session_id": p.str("session_id"),
			"block_id":   p.str("block_id"),
			"method":     m,
			"args":       args,
		})
	}
}

// termProcess maps pane.process_info. Herdr reports neither user IDs nor
// exit status, so the bridge assumes it runs as the same user as Herdr and
// leaves last_exit null. Like Rex, it returns argv0 but no other arguments.
func termProcess(ctx context.Context, b *Bridge, pane string) (any, error) {
	var r struct {
		Info struct {
			ShellPID int `json:"shell_pid"`
			FgPGID   int `json:"foreground_process_group_id"`
			Procs    []struct {
				PID  int      `json:"pid"`
				Name string   `json:"name"`
				Argv []string `json:"argv"`
				CWD  string   `json:"cwd"`
			} `json:"foreground_processes"`
		} `json:"process_info"`
	}
	if err := b.call(ctx, "pane.process_info", map[string]any{"pane_id": pane}, &r); err != nil {
		return nil, err
	}
	uid := os.Getuid()
	name := ""
	if u, err := user.Current(); err == nil {
		name = u.Username
	}
	home, _ := os.UserHomeDir()
	var fg, child any
	for _, p := range r.Info.Procs {
		proc := map[string]any{"pid": p.PID, "user_id": uid, "name": p.Name}
		if name != "" {
			proc["user"] = name
		}
		if len(p.Argv) > 0 { // Herdr's argv0 field drops the login dash; argv[0] keeps it
			proc["argv0"] = p.Argv[0]
		}
		if p.CWD != "" {
			proc["cwd"] = p.CWD
		}
		if p.PID == r.Info.FgPGID || fg == nil {
			fg = proc
		}
		if p.PID == r.Info.ShellPID {
			child = proc
		}
	}
	return map[string]any{"last_exit": nil, "child": child, "foreground": fg, "ancestors": nil, "home": home}, nil
}

// hBlockEvent forwards keys, pastes, mouse and wheel events. Focus has no
// Herdr counterpart for a single pane and is accepted without effect.
func hBlockEvent(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sid := p.str("session_id")
	if sid != "" {
		if _, err := b.herdrID(sid, "session"); err != nil {
			return nil, err
		}
	}
	blockID := p.str("block_id")
	pane, err := b.herdrID(blockID, "block")
	if err != nil {
		return nil, err
	}
	if sid != "" {
		if _, err := b.checkBlockInSession(ctx, sid, blockID, pane); err != nil {
			return nil, err
		}
	}
	ev := p.obj("event")
	switch ev.str("type") {
	case "paste":
		b.unscroll(ctx, pane)
		return nil, b.call(ctx, "pane.send_text",
			map[string]any{
				"pane_id": pane,
				"text":    ev.obj("payload").str("text"),
			}, nil)
	case "key":
		k := ev.obj("payload")
		if inner := k.obj("key"); inner != nil { // payload may wrap the key object
			k = inner
		}
		return nil, b.sendKey(ctx, pane, k)
	case "mouse":
		return nil, b.mouseEvent(ctx, c, pane, ev.obj("payload"))
	case "wheel":
		return nil, b.wheelEvent(ctx, pane, ev.obj("payload"))
	case "focus":
		return nil, nil
	}
	return nil, rex.NewError(rex.CodeBadRequest, "unsupported block event type "+ev.str("type"), 400)
}

var handlers map[string]handler

// since is the API revision that added a method, as the real server's
// revision_too_low names it. Missing means older
// than the bridge's lowest revision.
var since = map[string]int{
	"session.set_layer_state": 9,
	"focus_history.reverse":   19,
	"client.undo_close":       20,
	"session.transfer_window": 22,
	"server.pairing.open":     30,
	"server.pairing.confirm":  30,
	"server.pairing.reject":   30,
	"server.pairing.remove":   30,
	"server.pairing.close":    30,
}

// idempotent methods take idempotency_key: a repeated key returns the
// earlier result without creating anything.
var idempotent = map[string]bool{
	"session.create": true, "session.new_window": true, "session.new_split": true,
	"session.new_layer": true, "session.new_block": true,
}

func init() {
	handlers = map[string]handler{
		"server.status":                  hStatus,
		"server.version":                 hVersion,
		"session.list":                   hList,
		"session.view":                   hView,
		"session.attach":                 hAttach,
		"session.attach_all":             hAttachAll,
		"session.bootstrap":              hBootstrap,
		"session.create":                 hCreate,
		"session.destroy":                hDestroy,
		"session.set_label":              hSetLabel,
		"session.new_window":             hNewWindow,
		"session.close_window":           tabOp("tab.close", false),
		"session.set_window_label":       tabOp("tab.rename", true),
		"session.focus_window":           tabOp("tab.focus", false),
		"session.focus_block":            hFocusBlock,
		"session.new_split":              hNewSplit,
		"session.set_block_label":        hSetBlockLabel,
		"session.zoom_block":             hZoom,
		"session.swap_blocks":            hSwap,
		"session.resize_pane":            hResizePane,
		"session.list_blocks":            hListBlocks,
		"session.describe_block":         hDescribeBlock,
		"block.close":                    hBlockClose,
		"session.float_block":            hFloatBlock,
		"session.resize_layer":           hResizeLayer,
		"session.raise_layer":            restack(true),
		"session.lower_layer":            restack(false),
		"session.close_layer":            hCloseLayer,
		"session.set_layer_state":        hSetLayerState,
		"focus_history.reverse":          hFocusHistory,
		"client.undo_close":              hUndoClose,
		"session.transfer_window":        hTransferWindow,
		"session.new_layer":              hNewLayer,
		"session.move_block":             hMoveBlock,
		"block.method":                   hBlockMethod,
		"block.event":                    hBlockEvent,
		"block_creator.list":             hCreators,
		"target.resolve":                 hResolve,
		"target.complete":                hComplete,
		"client.key":                     hClientKey,
		"session.own_block":              hOwnBlock,
		"hosts.list":                     hHostsList,
		"client.keymap":                  hKeymap,
		"session.disown_block":           hDisownBlock,
		"session.focus_next_pane":        focusPane(1),
		"session.focus_previous_pane":    focusPane(-1),
		"session.focus_next_window":      focusWindow(1),
		"session.focus_previous_window":  focusWindow(-1),
		"session.focus_direction":        hFocusDirection,
		"session.move":                   hMove,
		"session.move_window":            hMoveWindow,
		"session.list_clients":           hListClients,
		"session.help":                   hSessionHelp,
		"client.inspect":                 hClientInspect,
		"client.perform":                 hClientPerform,
		"client.reply":                   hClientReply,
		"client.action":                  hClientAction,
		"client.set_script":              hClientSetScript,
		"server.config_reload":           hConfigReload,
		"session.new_block":              hNewBlock,
		"session.detach_block":           hDetachBlock,
		"hosts.put":                      hHostsPut,
		"hosts.remove":                   hHostsRemove,
		"server.stop":                    hServerStop,
		"server.apple.privacy_status":    notSupported("Herdrex does not manage macOS TCC permissions"),
		"server.apple.grant_file_access": notSupported("Herdrex does not manage macOS file access"),
		"server.pairing.open":            notSupported("Herdrex does not support Rex pairing"),
		"server.pairing.confirm":         notSupported("Herdrex does not support Rex pairing"),
		"server.pairing.reject":          notSupported("Herdrex does not support Rex pairing"),
		"server.pairing.remove":          notSupported("Herdrex does not support Rex pairing"),
		"server.pairing.close":           notSupported("Herdrex does not support Rex pairing"),
		"server.tailscale.enable":        notSupported("Herdrex uses the host tailnet directly (--ts)"),
		"server.tailscale.disable":       notSupported("Herdrex uses the host tailnet directly (--ts)"),
		"server.tailscale.login":         notSupported("Herdrex uses the host tailnet directly (--ts)"),
		"server.tailscale.logout":        notSupported("Herdrex uses the host tailnet directly (--ts)"),
		"server.tailscale.rename":        notSupported("Herdrex uses the host tailnet directly (--ts)"),
	}
	for name, h := range handlers {
		if focusMoving[name] {
			handlers[name] = trackFocus(h)
		}
	}
	for _, m := range terminalMethods { // top-level form: com.superlogical.terminal.<m>
		handlers[rex.TerminalCreator+"."+m] = terminalMethod(m)
	}
}

const pasteStart, pasteEnd = "\x1b[200~", "\x1b[201~"

// pasted returns the text of a write that is exactly one bracketed paste,
// the form Herdr's attach input recognizes.
func pasted(data string) (string, bool) {
	rest, ok := strings.CutPrefix(data, pasteStart)
	if !ok {
		return "", false
	}
	text, after, ok := strings.Cut(rest, pasteEnd)
	return text, ok && after == ""
}

// pasteInput delivers a bracketed paste. Through the pane's controlling
// attach, Herdr marks it again only if the program asked for bracketed paste,
// as it does for its own attach client. pane.send_text would pass the markers
// to a program that never asked for them, so without that attach the text
// goes unmarked.
func (b *Bridge) pasteInput(ctx context.Context, pane, data, text string) error {
	if h := b.hub(pane); h != nil && h.control {
		return h.conn.Input([]byte(data))
	}
	return b.call(ctx, "pane.send_text", map[string]any{"pane_id": pane, "text": text}, nil)
}
