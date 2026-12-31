package tmux

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	defaultWidth  = 160
	defaultHeight = 48
)

// Format record and field separators use per-process printable ASCII tokens
// rather than raw control characters: tmux 3.4–3.5a run cmdq_print output
// through utf8_stravisx(..., VIS_OCTAL|VIS_CSTYLE|VIS_NOSLASH), which rewrites
// C0 control bytes like 0x1e/0x1f into literal \036/\037 without escaping '\'.
var (
	sepTag = func() string {
		if s, err := randomHex(8); err == nil {
			return s
		}
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}()
	recordSep = "_hrxR" + sepTag + "_"
	fieldSep  = "_hrxF" + sepTag + "_"
	sepRe     = "_hrx[RF]" + sepTag + "_"
)

// CLIDriver drives tmux by running its command line, or through the control
// client of WatchTopology while one is attached: a tmux process costs tens
// of milliseconds to start, more over SSH, and a control client's command
// well under one.
type CLIDriver struct {
	Target Target

	ctl        atomic.Pointer[sessionStream]
	onTopology atomic.Pointer[func()]
	noRawPaste atomic.Bool
	version    atomic.Pointer[string] // the server's, as Ping last read it
}

// NewCLIDriver returns a driver for the server at t.
func NewCLIDriver(t Target) *CLIDriver { return &CLIDriver{Target: t} }

func (d *CLIDriver) run(ctx context.Context, args ...string) (string, error) {
	if s := d.ctl.Load(); s != nil && viaControl(args) {
		out, err := runControl(ctx, s, args)
		switch {
		case errors.Is(err, errNotSent), errors.Is(err, errStreamClosed) && readOnly(args):
		case errors.Is(err, errStreamClosed) && killing(args):
			if _, err := d.exec(ctx, args); err != nil && !IsNotFound(err) {
				return "", err
			}
			return "", nil
		default:
			return out, err
		}
	}
	return d.exec(ctx, args)
}

// readOnly says whether a command changes nothing, so that running it again
// is harmless.
func readOnly(args []string) bool {
	switch name := commandName(args); name {
	case "capture-pane", "display-message", "has-session", "show-options":
		return true
	default:
		return strings.HasPrefix(name, "list-")
	}
}

func (d *CLIDriver) exec(ctx context.Context, args []string) (string, error) {
	return d.execInput(ctx, args, nil)
}

// execInput is exec with in fed to tmux's standard input when in is not nil.
func (d *CLIDriver) execInput(ctx context.Context, args []string, in []byte) (string, error) {
	// tmux's command line ends a command at a word that ends in ";", and
	// takes "\;" for a ";" of the word.
	words := slices.Clone(args)
	for i, a := range words {
		if strings.HasSuffix(a, ";") {
			words[i] = a[:len(a)-1] + "\\;"
		}
	}
	cmd := d.Target.command(ctx, words...)
	if in != nil {
		cmd.Stdin = bytes.NewReader(in)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("tmux %s: %s", commandName(args), msg)
	}
	return stdout.String(), nil
}

func commandName(args []string) string {
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			return a
		}
	}
	return ""
}

// viaControl says whether a command can run through a control client, which
// reads a command a line. capture-pane prints the pane's text, which in a
// control client's answer could hold a line that ends the answer.
func viaControl(args []string) bool {
	if commandName(args) == "capture-pane" {
		return false
	}
	return !slices.ContainsFunc(args, func(a string) bool { return strings.ContainsAny(a, "\r\n") })
}

// killing says whether a command kills something. tmux answers one that
// takes the control client's own session before the client exits, but
// commands sent after it then get no answer, and a kill that got none may
// or may not have run.
func killing(args []string) bool {
	return strings.HasPrefix(commandName(args), "kill-")
}

// runControl runs a command through the control client and returns what
// the tmux command line would have printed.
func runControl(ctx context.Context, s *sessionStream, args []string) (string, error) {
	if len(args) > 0 && args[0] == "-N" { // runNoStart's, for a server that runs anyway
		args = args[1:]
	}
	words := make([]string, len(args))
	for i, a := range args {
		words[i] = tq(a)
	}
	lines, err := s.exec(ctx, strings.Join(words, " "))
	if err != nil {
		if errors.Is(err, errStreamClosed) || ctx.Err() != nil {
			return "", err
		}
		return "", fmt.Errorf("tmux %s: %s", commandName(args), err)
	}
	if len(lines) == 0 {
		return "", nil
	}
	return strings.Join(lines, "\n") + "\n", nil
}

// runNoStart is run that never starts a server.
func (d *CLIDriver) runNoStart(ctx context.Context, args ...string) (string, error) {
	return d.run(ctx, append([]string{"-N"}, args...)...)
}

func lines(s string) []string {
	var out []string
	for l := range strings.Lines(s) {
		l = strings.TrimRight(l, "\r\n")
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

func (d *CLIDriver) Ping(ctx context.Context) (ServerInfo, error) {
	out, err := d.runNoStart(ctx, "display-message", "-p", "#{pid}\t#{socket_path}\t#{version}\t#{host}\t#{@rex_session_order}")
	if err != nil {
		return ServerInfo{}, err
	}
	f := strings.Split(strings.TrimRight(out, "\r\n"), "\t")
	if len(f) < 3 {
		return ServerInfo{}, fmt.Errorf("tmux: unexpected display-message output %q", out)
	}
	pid, _ := strconv.Atoi(f[0])
	v := f[2]
	d.version.Store(&v)
	info := ServerInfo{PID: pid, SocketPath: f[1], Version: v}
	if len(f) > 3 {
		info.Host = f[3]
	}
	if len(f) > 4 {
		info.SessionOrder = f[4]
	}
	return info, nil
}

func parseSessionOrder(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	for part := range strings.SplitSeq(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// reportsFocus says whether the server is known to be tmux 3.3 or newer,
// which lists the focused flag of its clients.
func (d *CLIDriver) reportsFocus() bool {
	v := d.version.Load()
	if v == nil {
		return false
	}
	s := strings.TrimPrefix(strings.TrimPrefix(*v, "tmux "), "next-")
	if _, _, ok := parseVersion(s); !ok {
		return false
	}
	return !older(s, "3.3")
}

func records(s string) []string {
	parts := strings.Split(s, recordSep)
	if len(parts) <= 1 {
		return nil
	}
	out := make([]string, 0, len(parts)-1)
	for _, r := range parts[1:] {
		r = strings.TrimRight(r, "\r\n")
		if r != "" {
			out = append(out, r)
		}
	}
	return out
}

// fields is the format of a record of the names. A name with a "~" in
// front is free text, such as a title, in which tmux replaces the record
// and field separators, so that they never split it.
func fields(names ...string) string {
	parts := make([]string, len(names))
	for i, n := range names {
		if free, ok := strings.CutPrefix(n, "~"); ok {
			parts[i] = "#{s/" + sepRe + "/_/:" + free + "}"
			continue
		}
		parts[i] = "#{" + n + "}"
	}
	return recordSep + strings.Join(parts, fieldSep)
}

const (
	sessionFields = 7
	windowFields  = 10
	paneFields    = 32
)

var (
	sessionFormat = fields("session_id", "~session_name", "session_created", "session_attached", "~@rex_session_label", "~@rex_synced_name", "~@rex_session_id")
	windowFormat  = fields("window_id", "session_id", "window_index", "~window_name", "window_active", "window_width", "window_height",
		"window_zoomed_flag", "~@rex_win_key", "window_layout")
	paneFormat = fields("pane_id", "session_id", "window_id", "pane_index", "pane_active", "pane_width", "pane_height", "pane_left", "pane_top",
		"~pane_title", "~pane_current_path", "~pane_current_command", "~pane_start_command", "pane_pid", "pane_dead", "pane_dead_status", "pane_dead_signal",
		"alternate_on", "bracket_paste_flag", "mouse_any_flag", "mouse_sgr_flag", "mouse_button_flag", "mouse_all_flag", "pane_in_mode",
		"~@rex_label", "~@rex_float_parent", "~@rex_float_layer", "~@rex_float_bounds", "~@rex_float_min", "~@rex_float_z", "pane_tty", "~@rex_block_id")
)

func (d *CLIDriver) Snapshot(ctx context.Context) (Snapshot, error) {
	var snap Snapshot
	info, err := d.Ping(ctx)
	if err != nil {
		return snap, err
	}
	snap.Host = info.Host
	snap.SessionOrder = parseSessionOrder(info.SessionOrder)
	sout, err := d.runNoStart(ctx, "list-sessions", "-F", sessionFormat)
	if err != nil {
		if strings.Contains(err.Error(), "no sessions") {
			return snap, nil
		}
		return snap, err
	}
	if len(records(sout)) == 0 {
		return snap, nil
	}
	wout, err := d.runNoStart(ctx, "list-windows", "-a", "-F", windowFormat)
	if err != nil {
		return snap, err
	}
	pout, err := d.runNoStart(ctx, "list-panes", "-a", "-F", paneFormat)
	if err != nil {
		return snap, err
	}
	atoi := func(s string) int { n, _ := strconv.Atoi(s); return n }
	flag := func(s string) bool { return s != "" && s != "0" }
	for _, l := range records(sout) {
		f := strings.Split(l, fieldSep)
		if len(f) != sessionFields {
			continue
		}
		c, _ := strconv.ParseInt(f[2], 10, 64)
		snap.Sessions = append(snap.Sessions, Session{ID: f[0], Name: f[1], Created: c, Attached: atoi(f[3]), RexLabel: f[4], RexSyncedName: f[5], RexSessionID: f[6]})
	}
	for _, l := range records(wout) {
		f := strings.Split(l, fieldSep)
		if len(f) != windowFields {
			continue
		}
		snap.Windows = append(snap.Windows, Window{
			ID: f[0], SessionID: f[1], Index: atoi(f[2]), Name: f[3], Active: flag(f[4]),
			Width: atoi(f[5]), Height: atoi(f[6]), Zoomed: flag(f[7]), RexWinKey: f[8], Layout: f[9],
		})
	}
	for _, l := range records(pout) {
		f := strings.Split(l, fieldSep)
		if len(f) != paneFields {
			continue
		}
		p := Pane{
			ID: f[0], SessionID: f[1], WindowID: f[2], Index: atoi(f[3]), Active: flag(f[4]),
			Width: atoi(f[5]), Height: atoi(f[6]), Left: atoi(f[7]), Top: atoi(f[8]),
			Title: f[9], CurrentPath: f[10], CurrentCommand: f[11], StartCommand: f[12], PID: atoi(f[13]),
			Dead: flag(f[14]), DeadSignal: f[16],
			AlternateOn: flag(f[17]), BracketPaste: flag(f[18]), MouseAny: flag(f[19]), MouseSGR: flag(f[20]),
			MouseButton: flag(f[21]), MouseAll: flag(f[22]), InMode: flag(f[23]),
			RexLabel: f[24], RexBlockID: f[31], FloatParent: f[25], FloatLayer: f[26], FloatBounds: f[27], FloatMinimized: f[28] == "1", FloatZ: atoi(f[29]), TTY: f[30],
		}
		if p.Dead && f[15] != "" {
			n := atoi(f[15])
			p.DeadStatus = &n
		}
		snap.Panes = append(snap.Panes, p)
	}
	return snap, nil
}

const processFields = 7

var processFormat = fields("pane_id", "session_id", "pane_pid", "~pane_current_command", "~pane_current_path", "pane_tty", "pane_dead")

func (d *CLIDriver) PaneProcesses(ctx context.Context) ([]Pane, error) {
	out, err := d.runNoStart(ctx, "list-panes", "-a", "-F", processFormat)
	if err != nil {
		// tmux 3.8 says "no current target" when the server has no sessions.
		if msg := err.Error(); strings.Contains(msg, "no sessions") || strings.Contains(msg, "no current target") {
			return nil, nil
		}
		return nil, err
	}
	var panes []Pane
	for _, l := range records(out) {
		f := strings.Split(l, fieldSep)
		if len(f) != processFields {
			continue
		}
		pid, _ := strconv.Atoi(f[2])
		panes = append(panes, Pane{
			ID: f[0], SessionID: f[1], PID: pid, CurrentCommand: f[3], CurrentPath: f[4], TTY: f[5], Dead: f[6] != "" && f[6] != "0",
		})
	}
	return panes, nil
}

func spawnCommand(p SpawnParams) []string {
	switch {
	case p.Line != "":
		return []string{"--", p.Line}
	case len(p.Argv) == 1:
		return []string{"--", "exec " + ShellQuote(p.Argv[0])}
	case len(p.Argv) >= 2:
		return append([]string{"--"}, p.Argv...)
	}
	return nil
}

func envArgs(env map[string]string) []string {
	var out []string
	for _, k := range slices.Sorted(maps.Keys(env)) {
		out = append(out, "-e", k+"="+env[k])
	}
	return out
}

var spawnFormat = fields("session_id", "window_id", "pane_id", "~pane_current_path")

func parseSpawn(out string) (SpawnResult, error) {
	l := records(out)
	if len(l) == 0 {
		return SpawnResult{}, errors.New("tmux: no output from the command that creates a pane")
	}
	f := strings.SplitN(l[0], fieldSep, 4)
	if len(f) < 4 {
		return SpawnResult{}, fmt.Errorf("tmux: unexpected spawn output %q", l[0])
	}
	return SpawnResult{SessionID: f[0], WindowID: f[1], PaneID: f[2], CWD: f[3]}, nil
}

func (d *CLIDriver) NewSession(ctx context.Context, p SpawnParams) (SpawnResult, error) {
	w, h := p.Width, p.Height
	if w <= 0 {
		w = defaultWidth
	}
	if h <= 0 {
		h = defaultHeight
	}
	args := []string{"new-session", "-d", "-P", "-F", spawnFormat, "-x", strconv.Itoa(w), "-y", strconv.Itoa(h)}
	if p.SessionName != "" {
		args = append(args, "-s", p.SessionName)
	}
	if p.WindowName != "" {
		args = append(args, "-n", p.WindowName)
	}
	if p.CWD != "" {
		args = append(args, "-c", p.CWD)
	}
	args = append(args, envArgs(p.Env)...)
	args = append(args, spawnCommand(p)...)
	out, err := d.run(ctx, args...)
	if err != nil {
		return SpawnResult{}, err
	}
	return parseSpawn(out)
}

func (d *CLIDriver) KillSession(ctx context.Context, id string) error {
	if s := d.ctl.Load(); s != nil && s.currentSession() == id {
		if out, err := runControl(ctx, s, []string{"list-sessions", "-F", "#{session_id}"}); err == nil {
			for _, other := range lines(out) {
				if other != "" && other != id {
					_, _ = runControl(ctx, s, []string{"switch-client", "-t", other})
					break
				}
			}
		}
	}
	_, err := d.run(ctx, "kill-session", "-t", id)
	return err
}

func (d *CLIDriver) RenameSession(ctx context.Context, id, name string) error {
	_, err := d.run(ctx, "rename-session", "-t", id, "--", name)
	return err
}

func (d *CLIDriver) SetOption(ctx context.Context, scope, target, key, val string) error {
	args := []string{"set-option"}
	switch scope {
	case "server":
		args = append(args, "-s")
	case "window":
		args = append(args, "-w")
	case "pane":
		args = append(args, "-p")
	}
	if val == "" {
		args = append(args, "-u")
	}
	if scope != "server" && target != "" {
		args = append(args, "-t", target)
	}
	args = append(args, key)
	if val != "" {
		args = append(args, val)
	}
	_, err := d.run(ctx, args...)
	return err
}

func (d *CLIDriver) UnsetEnvironment(ctx context.Context, sessionID string, keys ...string) error {
	for _, k := range keys {
		if _, err := d.run(ctx, "set-environment", "-t", sessionID, "-u", k); err != nil {
			return err
		}
	}
	return nil
}

func (d *CLIDriver) NewWindow(ctx context.Context, p SpawnParams) (SpawnResult, error) {
	args := []string{"new-window", "-P", "-F", spawnFormat, "-t", p.SessionID + ":"}
	if p.Detached {
		args = append(args, "-d")
	}
	if p.WindowName != "" {
		args = append(args, "-n", p.WindowName)
	}
	if p.CWD != "" {
		args = append(args, "-c", p.CWD)
	}
	args = append(args, envArgs(p.Env)...)
	args = append(args, spawnCommand(p)...)
	out, err := d.run(ctx, args...)
	if err != nil {
		return SpawnResult{}, err
	}
	return parseSpawn(out)
}

func (d *CLIDriver) KillWindow(ctx context.Context, id string) error {
	_, err := d.run(ctx, "kill-window", "-t", id)
	return err
}

func (d *CLIDriver) RenameWindow(ctx context.Context, id, label string) error {
	if label == "" {
		_, err := d.run(ctx, "set-option", "-w", "-u", "-t", id, "automatic-rename")
		return err
	}
	if _, err := d.run(ctx, "rename-window", "-t", id, "--", label); err != nil {
		return err
	}
	_, err := d.run(ctx, "set-option", "-w", "-t", id, "automatic-rename", "off")
	return err
}

func (d *CLIDriver) SelectWindow(ctx context.Context, sessionID, windowID string) error {
	_, err := d.run(ctx, "select-window", "-t", sessionID+":"+windowID)
	return err
}

func (d *CLIDriver) MoveWindow(ctx context.Context, src, win, dst, before string, focus bool) error {
	args := []string{"move-window"}
	if !focus {
		args = append(args, "-d")
	}
	switch {
	case before != "":
		args = append(args, "-b", "-s", src+":"+win, "-t", dst+":"+before)
	case src == dst:
		args = append(args, "-a", "-s", src+":"+win, "-t", dst+":{end}")
	default:
		args = append(args, "-s", src+":"+win, "-t", dst+":")
	}
	_, err := d.run(ctx, args...)
	return err
}

func (d *CLIDriver) ResizeWindow(ctx context.Context, id string, cols, rows uint16) error {
	_, err := d.run(ctx, "resize-window", "-t", id, "-x", strconv.Itoa(int(cols)), "-y", strconv.Itoa(int(rows)))
	return err
}

func (d *CLIDriver) WindowOption(ctx context.Context, id, key string) (string, error) {
	out, err := d.run(ctx, "show-options", "-wqv", "-t", id, key)
	return strings.TrimRight(out, "\r\n"), err
}

func (d *CLIDriver) Clients(ctx context.Context) ([]Client, error) {
	out, err := d.runNoStart(ctx, "list-clients", "-F", "#{client_control_mode}\t#{client_activity}\t#{session_id}\t#{window_id}\t#{client_flags}")
	if err != nil {
		return nil, err
	}
	var cs []Client
	reported := false // tmux 3.3 and newer list focused, on control clients too
	for _, line := range lines(out) {
		f := strings.Split(line, "\t")
		if len(f) < 5 {
			continue
		}
		act, _ := strconv.ParseInt(f[1], 10, 64)
		focused := slices.Contains(strings.Split(f[4], ","), "focused")
		reported = reported || focused
		cs = append(cs, Client{Control: f[0] == "1", Activity: act, Focused: focused, Session: f[2], Window: f[3]})
	}
	if !reported && !d.reportsFocus() {
		for i := range cs {
			cs[i].Focused = true
		}
	}
	return cs, nil
}

func (d *CLIDriver) SplitWindow(ctx context.Context, p SpawnParams) (SpawnResult, error) {
	args := []string{"split-window", "-d", "-P", "-F", spawnFormat, "-t", p.TargetPane}
	if p.Horizontal {
		args = append(args, "-h")
	} else {
		args = append(args, "-v")
	}
	if p.Before {
		args = append(args, "-b")
	}
	if p.Percent > 0 && p.Percent < 100 {
		args = append(args, "-l", strconv.Itoa(p.Percent)+"%")
	}
	if p.CWD != "" {
		args = append(args, "-c", p.CWD)
	}
	args = append(args, envArgs(p.Env)...)
	args = append(args, spawnCommand(p)...)
	out, err := d.run(ctx, args...)
	if err != nil {
		return SpawnResult{}, err
	}
	return parseSpawn(out)
}

func (d *CLIDriver) KillPane(ctx context.Context, id string) error {
	_, err := d.run(ctx, "kill-pane", "-t", id)
	return err
}

func (d *CLIDriver) SelectPane(ctx context.Context, id string, keepZoom bool) error {
	args := []string{"select-pane"}
	if keepZoom {
		args = append(args, "-Z")
	}
	_, err := d.run(ctx, append(args, "-t", id)...)
	return err
}

func (d *CLIDriver) SwapPane(ctx context.Context, src, dst string) error {
	_, err := d.run(ctx, "swap-pane", "-d", "-s", src, "-t", dst)
	return err
}

func (d *CLIDriver) JoinPane(ctx context.Context, src, dst string, horizontal, before bool, percent int) error {
	args := []string{"join-pane", "-d"}
	if horizontal {
		args = append(args, "-h")
	} else {
		args = append(args, "-v")
	}
	if before {
		args = append(args, "-b")
	}
	if percent > 0 && percent < 100 {
		args = append(args, "-l", strconv.Itoa(percent)+"%")
	}
	_, err := d.run(ctx, append(args, "-s", src, "-t", dst)...)
	return err
}

func (d *CLIDriver) BreakPane(ctx context.Context, src string) (string, error) {
	out, err := d.run(ctx, "break-pane", "-d", "-P", "-F", "#{window_id}", "-s", src)
	if err != nil {
		return "", err
	}
	l := lines(out)
	if len(l) == 0 {
		return "", errors.New("tmux: break-pane printed no window")
	}
	return l[0], nil
}

func (d *CLIDriver) ResizePane(ctx context.Context, id, dir string, amount int) error {
	flag := "-" + dir
	switch dir {
	case "x", "y", "L", "R", "U", "D":
	default:
		return fmt.Errorf("tmux: resize direction %q", dir)
	}
	_, err := d.run(ctx, "resize-pane", "-t", id, flag, strconv.Itoa(amount))
	return err
}

func (d *CLIDriver) SetZoom(ctx context.Context, windowID, paneID string, want bool) error {
	out, err := d.run(ctx, "display-message", "-p", "-t", windowID, "#{window_panes}\t#{window_zoomed_flag}\t#{pane_id}")
	if err != nil {
		return err
	}
	f := strings.Split(strings.TrimSpace(out), "\t")
	if len(f) < 3 {
		return fmt.Errorf("tmux: unexpected window state %q", out)
	}
	if f[0] == "1" {
		return nil // tmux does not zoom a window of one pane
	}
	zoomed, active := f[1] == "1", f[2]
	if !want {
		if !zoomed {
			return nil
		}
		_, err = d.run(ctx, "resize-pane", "-Z", "-t", paneID)
		return err
	}
	if zoomed && active == paneID {
		return nil
	}
	if zoomed {
		_, err = d.run(ctx, "select-pane", "-Z", "-t", paneID)
		return err
	}
	if _, err := d.run(ctx, "select-pane", "-t", paneID); err != nil {
		return err
	}
	_, err = d.run(ctx, "resize-pane", "-Z", "-t", paneID)
	return err
}

func (d *CLIDriver) SendBytes(ctx context.Context, paneID string, data []byte) error {
	const chunk = 1024
	for len(data) > 0 {
		n := min(len(data), chunk)
		args := []string{"send-keys", "-H", "-t", paneID}
		for _, c := range data[:n] {
			args = append(args, fmt.Sprintf("%02x", c))
		}
		if _, err := d.run(ctx, args...); err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

func (d *CLIDriver) Paste(ctx context.Context, paneID string, data []byte) error {
	data = bytes.ReplaceAll(data, []byte{0}, nil)
	if len(data) == 0 {
		return nil
	}
	if s := d.ctl.Load(); s != nil {
		// Only a paste that never reached tmux goes again: one that ended
		// part way would paste its first part twice.
		if err := s.Paste(ctx, paneID, data); !errors.Is(err, errNotSent) {
			return err
		}
	}
	// tmux's client packs all of a command's arguments, each UTF-8 byte and
	// one NUL, into a 16 KiB imsg; a set-buffer of a 32 KiB payload fails
	// with "command too long". load-buffer reads the payload from stdin, off
	// the command line and out of the shell's quoting, and chunks only keep
	// one buffer's memory bounded.
	const chunk = 1 << 20
	for len(data) > 0 {
		n := min(len(data), chunk)
		if n < len(data) {
			// Do not split a UTF-8 character across two pastes.
			for back := 0; back < utf8.UTFMax && n > 0 && !utf8.RuneStart(data[n]); back++ {
				n--
			}
			if n == 0 {
				n = min(len(data), chunk)
			}
		}
		buf := fmt.Sprintf("herdrex-%s-%d", pasteTag, pastes.Add(1))
		if _, err := d.execInput(ctx, []string{"load-buffer", "-b", buf, "-"}, data[:n]); err != nil {
			cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, _ = d.exec(cctx, []string{"delete-buffer", "-b", buf})
			cancel()
			return err
		}
		useS := !d.noRawPaste.Load()
		flags := "-dp"
		if useS {
			flags = "-dpS"
		}
		_, err := d.exec(ctx, []string{"paste-buffer", flags, "-r", "-b", buf, "-t", paneID})
		if err != nil && useS && isUnknownPasteSFlag(err) {
			d.noRawPaste.Store(true)
			_, err = d.exec(ctx, []string{"paste-buffer", "-dp", "-r", "-b", buf, "-t", paneID})
		}
		if err != nil {
			cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, _ = d.exec(cctx, []string{"delete-buffer", "-b", buf})
			cancel()
			return err
		}
		data = data[n:]
	}
	return nil
}

func (d *CLIDriver) FormatPane(ctx context.Context, paneID string, escapeANSI, keepSpaces, unwrap bool, scrollbackLines int) (string, error) {
	args := []string{"capture-pane", "-p", "-t", paneID}
	if escapeANSI {
		args = append(args, "-e")
	}
	if unwrap {
		args = append(args, "-J")
	} else if keepSpaces {
		args = append(args, "-N")
	}
	if scrollbackLines > 0 {
		// On the alternate screen, capture-pane -S -N prepends normal-screen
		// scrollback above row 1 of the full-screen TUI.
		alt, err := d.run(ctx, "display-message", "-p", "-t", paneID, "#{alternate_on}")
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(alt) != "1" {
			args = append(args, "-S", "-"+strconv.Itoa(scrollbackLines))
		}
	}
	return d.exec(ctx, args) // the pane's text never goes through the control client
}

func (d *CLIDriver) ClearHistory(ctx context.Context, paneID string) error {
	_, err := d.run(ctx, "clear-history", "-t", paneID)
	return err
}

func (d *CLIDriver) Close() error { return nil }

// Server is a tmux server this process started, and so may stop.
type Server struct {
	Target Target
	dir    string // removed on Stop, when not empty
	socket string // the socket file tmux leaves behind, removed on Stop
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func startServer(ctx context.Context, t Target, config string) error {
	var args []string
	if config != "" {
		args = append(args, "-f", config)
	}
	args = append(args, "start-server", ";", "set-option", "-s", "exit-empty", "off")
	cmd := t.command(ctx, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("tmux start-server: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// StartIsolatedServer starts a tmux server of its own, with no configuration
// file, on the socket "herdrex-test-<random>", and ends only that server on
// Stop. It never reaches the user's tmux. via is the Target's Via.
func StartIsolatedServer(ctx context.Context, via ...string) (*Server, error) {
	id, err := randomHex(6)
	if err != nil {
		return nil, err
	}
	t := Target{SocketName: "herdrex-test-" + id, Via: via}
	if err := startServer(ctx, t, "/dev/null"); err != nil {
		return nil, err
	}
	s := &Server{Target: t}
	d := NewCLIDriver(t)
	if info, err := d.Ping(ctx); err == nil {
		s.socket = info.SocketPath
	}
	if _, err := d.run(ctx, "set-option", "-g", "history-limit", "5000"); err != nil {
		s.Stop(context.Background())
		return nil, err
	}
	return s, nil
}

// StartServerAt starts a tmux server at t. It fails when one already runs
// there, so that Stop never ends a server that is not ours.
func StartServerAt(ctx context.Context, t Target) (*Server, error) {
	if _, err := NewCLIDriver(t).Ping(ctx); err == nil {
		return nil, fmt.Errorf("tmux server is already running at %s", t.Label())
	}
	if t.SocketPath != "" {
		if len(t.Via) == 0 {
			if err := os.MkdirAll(filepath.Dir(t.SocketPath), 0o700); err != nil {
				return nil, err
			}
		} else if out, err := t.exec(ctx, "mkdir", "-p", "-m", "700", "--", filepath.Dir(t.SocketPath)).CombinedOutput(); err != nil {
			return nil, fmt.Errorf("mkdir %s: %v: %s", filepath.Dir(t.SocketPath), err, strings.TrimSpace(string(out)))
		}
	}
	if err := startServer(ctx, t, ""); err != nil {
		return nil, err
	}
	s := &Server{Target: t}
	if info, err := NewCLIDriver(t).Ping(ctx); err == nil {
		s.socket = info.SocketPath
	} else if t.SocketPath != "" {
		s.socket = t.SocketPath
	}
	return s, nil
}

// Stop ends the server and removes what Start made.
func (s *Server) Stop(ctx context.Context) error {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err := NewCLIDriver(s.Target).run(cctx, "kill-server")
	if err != nil && strings.Contains(err.Error(), "no server running") {
		err = nil
	}
	if s.dir != "" {
		err = errors.Join(err, os.RemoveAll(s.dir))
	}
	switch {
	case s.socket != "" && len(s.Target.Via) > 0:
		if out, rerr := s.Target.exec(cctx, "rm", "-f", "--", s.socket).CombinedOutput(); rerr != nil {
			err = errors.Join(err, fmt.Errorf("remove %s: %v: %s", s.socket, rerr, strings.TrimSpace(string(out))))
		}
	case s.socket != "":
		if rerr := os.Remove(s.socket); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			err = errors.Join(err, rerr)
		}
	}
	return err
}
