package hc

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// HelloParams initiates a framed connection with herdr-core.
type HelloParams struct {
	Generation int  `json:"generation"`
	Framed     bool `json:"framed"`
}

// CoreInfo identifies a herdr-core instance.
type CoreInfo struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// HelloResult is returned by the hello handshake.
type HelloResult struct {
	Generation int      `json:"generation"`
	Core       CoreInfo `json:"core"`
	Methods    []string `json:"methods,omitempty"`
	Features   []string `json:"features,omitempty"`
}

// HasFeature reports whether feature is advertised by the core.
func (h HelloResult) HasFeature(feature string) bool {
	return slices.Contains(h.Features, feature)
}

// Labels holds terminal key-value labels and unmarshals from either a JSON
// object {"k":"v"} or a JSON array ["k=v"].
type Labels map[string]string

func (l *Labels) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		*l = nil
		return nil
	}
	if strings.HasPrefix(s, "{") {
		var m map[string]string
		if err := json.Unmarshal(data, &m); err != nil {
			return err
		}
		*l = Labels(m)
		return nil
	}
	if strings.HasPrefix(s, "[") {
		var arr []string
		if err := json.Unmarshal(data, &arr); err != nil {
			return err
		}
		m := make(map[string]string, len(arr))
		for _, kv := range arr {
			if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
				m[k] = v
			}
		}
		*l = Labels(m)
		return nil
	}
	return fmt.Errorf("hc: invalid labels JSON: %s", s)
}

// Clone returns a shallow copy of l.
func (l Labels) Clone() Labels {
	if len(l) == 0 {
		return nil
	}
	return Labels(maps.Clone(l))
}

// Status is a terminal's program status as hc reports it: the state word
// ("idle", "working", "done", "blocked", "error") and, when the program said
// them in its OSC 7501 report, its app, what a blocked program waits for
// (kind) and a message. hc sends an object, a bare string or null; older
// builds name the state "word".
type Status struct {
	State string
	App   string
	Kind  string
	Msg   string
}

func (st *Status) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	*st = Status{}
	if s == "" || s == "null" {
		return nil
	}
	if strings.HasPrefix(s, `"`) {
		return json.Unmarshal(data, &st.State)
	}
	if strings.HasPrefix(s, "{") {
		var obj struct {
			Word  string `json:"word"`
			State string `json:"state"`
			App   string `json:"app"`
			Kind  string `json:"kind"`
			Msg   string `json:"msg"`
		}
		if err := json.Unmarshal(data, &obj); err != nil {
			return err
		}
		*st = Status{State: cmp.Or(obj.State, obj.Word), App: obj.App, Kind: obj.Kind, Msg: obj.Msg}
	}
	return nil
}

// MarshalJSON writes the status as hc does: null for none, else an object.
func (st Status) MarshalJSON() ([]byte, error) {
	if st == (Status{}) {
		return []byte("null"), nil
	}
	type field struct {
		State string `json:"state"`
		App   string `json:"app,omitempty"`
		Kind  string `json:"kind,omitempty"`
		Msg   string `json:"msg,omitempty"`
	}
	return json.Marshal(field(st))
}

// SignalString unmarshals a terminal's signal field whether encoded as a JSON
// integer (real herdr-core schema: int32 | null), a JSON string (e.g. "SIGTERM"),
// or null.
type SignalString string

func (s *SignalString) UnmarshalJSON(data []byte) error {
	raw := strings.TrimSpace(string(data))
	if raw == "" || raw == "null" {
		*s = ""
		return nil
	}
	if strings.HasPrefix(raw, `"`) {
		var str string
		if err := json.Unmarshal(data, &str); err != nil {
			return err
		}
		*s = SignalString(str)
		return nil
	}
	var num int32
	if err := json.Unmarshal(data, &num); err != nil || num < 0 {
		return fmt.Errorf("hc: invalid signal JSON: %s", raw)
	}
	if num == 0 {
		*s = ""
		return nil
	}
	*s = SignalString(strconv.Itoa(int(num)))
	return nil
}

// Foreground describes the terminal's current foreground process group leader.
type Foreground struct {
	PID  int      `json:"pid"`
	Name string   `json:"name"`
	CWD  string   `json:"cwd,omitempty"`
	Argv []string `json:"argv,omitempty"`
}

// Argv0 returns the foreground process's argv[0], or "" when hc did not
// report one. Rex uses it to recognise agents whose process title (Name) is
// not the command, e.g. Claude Code reports its version as the title.
func (f *Foreground) Argv0() string {
	if f == nil || len(f.Argv) == 0 {
		return ""
	}
	return f.Argv[0]
}

// Terminal is one terminal reported by terminal.list / terminal.get.
type Terminal struct {
	ID         string       `json:"id,omitempty"`
	Address    string       `json:"address,omitempty"`
	Host       string       `json:"host,omitempty"`
	Name       string       `json:"name,omitempty"`
	Argv       []string     `json:"argv,omitempty"`
	Template   string       `json:"template,omitempty"`
	CWD        string       `json:"cwd,omitempty"`
	Parent     string       `json:"parent,omitempty"`
	Labels     Labels       `json:"labels,omitempty"`
	State      string       `json:"state,omitempty"` // "live" or "finished"
	Status     Status       `json:"status"`
	StatusMS   *int64       `json:"status_ms,omitempty"`
	AgentSince *int64       `json:"agent_since,omitempty"`
	Title      string       `json:"title,omitempty"`
	Foreground *Foreground  `json:"foreground,omitempty"`
	PID        int          `json:"pid,omitempty"`
	Cols       uint16       `json:"cols,omitempty"`
	Rows       uint16       `json:"rows,omitempty"`
	Keep       bool         `json:"keep,omitempty"`
	ExitCode   *int         `json:"exit_code,omitempty"`
	Signal     SignalString `json:"signal,omitempty"`
	Reason     string       `json:"reason,omitempty"`
	CreatedMS  int64        `json:"created_ms,omitempty"`
	FinishedMS *int64       `json:"finished_ms,omitempty"`
}

// CanonicalAddress returns t.Address if set, otherwise host/id or id.
func (t Terminal) CanonicalAddress() string {
	if t.Address != "" {
		return t.Address
	}
	if t.Host != "" && t.Host != "local" && t.ID != "" {
		return t.Host + "/" + t.ID
	}
	return t.ID
}

// MachineName returns the remote machine name, or "" for the local core.
func (t Terminal) MachineName() string {
	if i := strings.IndexByte(t.Address, '/'); i > 0 {
		return t.Address[:i]
	}
	if t.Host != "" && t.Host != "local" {
		return t.Host
	}
	return ""
}

// LocalID returns the machine-local terminal ID (e.g. "t7" from "vps/t7").
func (t Terminal) LocalID() string {
	if i := strings.IndexByte(t.Address, '/'); i >= 0 && i+1 < len(t.Address) {
		return t.Address[i+1:]
	}
	return cmp.Or(t.ID, t.Address)
}

// Machine is a remote machine configured in herdr-core (machine.list).
type Machine struct {
	Name      string `json:"name"`
	ID        string `json:"id,omitempty"`
	Host      string `json:"host,omitempty"`
	Target    string `json:"target,omitempty"`
	Via       bool   `json:"via,omitempty"`
	State     string `json:"state,omitempty"`
	Connected bool   `json:"connected,omitempty"`
	Temporary bool   `json:"temporary,omitempty"`
	Why       string `json:"why,omitempty"`
	Error     string `json:"error,omitempty"`
}

// IsConnected reports whether the remote machine line is currently connected.
func (m Machine) IsConnected() bool {
	return m.Connected || m.State == "connected"
}

// ListParams are arguments to terminal.list.
type ListParams struct {
	All    bool              `json:"all,omitempty"`
	Labels map[string]string `json:"labels,omitempty"`
}

// ListResult is returned by terminal.list.
type ListResult struct {
	Terminals      []Terminal `json:"terminals"`
	HiddenFinished int        `json:"hidden_finished"`
	Machines       []Machine  `json:"machines,omitempty"`
}

// RemoveResult is returned by terminal.rm.
type RemoveResult struct {
	Removed string `json:"removed"`
}

// MachinesResult is returned by machine.list.
type MachinesResult struct {
	Machines []Machine `json:"machines"`
}

// InitialSize is a terminal's width and height in character cells.
type InitialSize struct {
	Cols uint16 `json:"cols"`
	Rows uint16 `json:"rows"`
}

// Display reports viewer colors and cell dimensions for display queries.
type Display struct {
	FG     string     `json:"fg,omitempty"`
	BG     string     `json:"bg,omitempty"`
	Cursor string     `json:"cursor,omitempty"`
	Cell   *[2]uint32 `json:"cell,omitempty"`
}

// RunParams are arguments to terminal.run.
type RunParams struct {
	Argv          []string          `json:"argv,omitempty"`
	Line          string            `json:"line,omitempty"`
	Name          string            `json:"name,omitempty"`
	CWD           string            `json:"cwd,omitempty"`
	On            string            `json:"on,omitempty"`
	Env           map[string]string `json:"env,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
	Parent        string            `json:"parent,omitempty"`
	NoParent      bool              `json:"no_parent,omitempty"`
	NoNotify      bool              `json:"no_notify,omitempty"`
	OutliveParent bool              `json:"outlive_parent,omitempty"`
	Keep          bool              `json:"keep,omitempty"`
	Rm            bool              `json:"rm,omitempty"`
	Wait          bool              `json:"wait"`
	Size          *InitialSize      `json:"size,omitempty"`
	Display       *Display          `json:"display,omitempty"`
}

// RunResult is returned by terminal.run.
type RunResult struct {
	Address string `json:"address"`
	ID      string `json:"id,omitempty"`
	CWD     string `json:"cwd,omitempty"`
}

// PutParams are arguments to terminal.put.
type PutParams struct {
	Terminal string `json:"terminal"`
	Name     string `json:"name"`
	Data     string `json:"data"` // base64-encoded raw bytes (<= 8 MiB)
}

// PutResult is returned by terminal.put.
type PutResult struct {
	Path  string `json:"path"`
	Bytes int    `json:"bytes,omitempty"`
}

// ReadParams are arguments to terminal.read.
type ReadParams struct {
	Terminal string `json:"terminal"`
	Lines    int    `json:"lines,omitempty"`
}

// ReadResult is returned by terminal.read.
type ReadResult struct {
	Text     string `json:"text,omitempty"`
	Output   string `json:"output,omitempty"`
	Content  string `json:"content,omitempty"`
	Complete *bool  `json:"complete,omitempty"`
	How      string `json:"how,omitempty"`
	Why      string `json:"why,omitempty"`
}

// Body returns the screen text from whichever field the core populated.
func (r ReadResult) Body() string {
	return cmp.Or(r.Text, r.Output, r.Content)
}

// AttachParams are arguments to terminal.attach.
// Cols and Rows are required top-level fields in herdr-core's OpenRPC schema.
type AttachParams struct {
	Terminal            string   `json:"terminal"`
	Cols                uint16   `json:"cols"`
	Rows                uint16   `json:"rows"`
	Caller              string   `json:"caller,omitempty"`
	Observe             bool     `json:"observe,omitempty"`
	ResizeNotifications bool     `json:"resize_notifications,omitempty"`
	Resumed             bool     `json:"resumed,omitempty"`
	History             uint32   `json:"history,omitempty"`
	Display             *Display `json:"display,omitempty"`
}

// AttachResult is returned by terminal.attach.
type AttachResult struct {
	Channel             uint32 `json:"channel"`
	ResizeNotifications bool   `json:"resize_notifications,omitempty"`
	AutomaticInput      bool   `json:"automatic_input,omitempty"`
}

// SubscribeParams are arguments to events.subscribe.
type SubscribeParams struct {
	Terminal   string            `json:"terminal,omitempty"`
	ChildrenOf string            `json:"children_of,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
	Docs       []string          `json:"docs,omitempty"`
}

// SubscribeResult is returned by events.subscribe.
type SubscribeResult struct {
	Seq       uint64     `json:"seq"`
	Terminals []Terminal `json:"terminals,omitempty"`
	Channel   uint32     `json:"channel"`
}

// Event is one JSON-line notification delivered on an events.subscribe channel.
type Event struct {
	Seq      uint64          `json:"seq,omitempty"`
	Method   string          `json:"method,omitempty"`
	Type     string          `json:"type,omitempty"`
	Event    string          `json:"event,omitempty"`
	Terminal string          `json:"terminal,omitempty"`
	Address  string          `json:"address,omitempty"`
	Params   json.RawMessage `json:"params,omitempty"`
	Raw      json.RawMessage `json:"-"`
}

// DocGetParams are arguments to doc.get.
type DocGetParams struct {
	Name string `json:"name"`
	On   string `json:"on,omitempty"`
}

// DocGetResult is returned by doc.get.
type DocGetResult struct {
	Version uint64          `json:"version"`
	Value   json.RawMessage `json:"value"`
}

// DocSetParams are arguments to doc.set.
type DocSetParams struct {
	Name    string `json:"name"`
	On      string `json:"on,omitempty"`
	Version uint64 `json:"version"`
	Value   any    `json:"value"`
}

// DocSetResult is returned by doc.set.
type DocSetResult struct {
	Version uint64 `json:"version"`
}

// ExecParams are arguments to machine.exec.
type ExecParams struct {
	On      string            `json:"on,omitempty"`
	Line    string            `json:"line,omitempty"`
	Argv    []string          `json:"argv,omitempty"`
	CWD     string            `json:"cwd,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Input   string            `json:"input,omitempty"`
	Timeout float64           `json:"timeout,omitempty"`
}

// ExecResult is returned by machine.exec.
type ExecResult struct {
	Stdout    []byte `json:"stdout"`
	Stderr    []byte `json:"stderr"`
	Code      *int   `json:"code,omitempty"`
	Signal    *int   `json:"signal,omitempty"`
	Truncated bool   `json:"truncated"`
	TimedOut  bool   `json:"timed_out"`
	MS        uint64 `json:"ms"`
}

// RPCError is a JSON-RPC 2.0 error returned by herdr-core.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
	Kind    string          `json:"-"`
}

func (e *RPCError) parseKind() {
	if len(e.Data) == 0 {
		return
	}
	var d struct {
		Kind string `json:"kind"`
	}
	if json.Unmarshal(e.Data, &d) == nil && d.Kind != "" {
		e.Kind = d.Kind
	}
}

func (e *RPCError) Error() string {
	if e.Kind != "" {
		return fmt.Sprintf("hc rpc %s (%d): %s", e.Kind, e.Code, e.Message)
	}
	return fmt.Sprintf("hc rpc %d: %s", e.Code, e.Message)
}

// IsNotFound reports whether err indicates a missing terminal or resource.
func IsNotFound(err error) bool {
	if re, ok := errors.AsType[*RPCError](err); ok {
		if re.Kind == "not_found" || re.Code == -32003 {
			return true
		}
		if strings.Contains(strings.ToLower(re.Message), "not found") {
			return true
		}
	}
	return false
}
