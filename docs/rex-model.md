# The Rex model

Rex Server's capabilities are the contract. A backend converts its native
state into one Rex-shaped snapshot, `backend.Model`, and internal/backend
does the rest against that snapshot: the revision of each session, the
session and block events a change makes, `session.view`, `target.resolve`
and `target.complete`, and the data tickets of `session.bootstrap`. What
stays in a backend is the conversion from native state to the model, the
translation of each Rex operation into native commands, and what really
differs between them.

## Types

All live in internal/backend and are built from Rex's types only.

```go
type Model struct{ Sessions []ModelSession } // in Rex's session order

type ModelSession struct {
	ID, Label    string
	ActiveWindow string // the window the view names active; "" with none
	Windows      []ModelWindow
	Hidden       string // native state the view leaves out whose change still counts; "" none
}

type ModelWindow struct {
	View   WindowInfo // the view's window: label, layers, layout, focus, zooms; no owners
	Focus  string     // the block a key with no block goes to
	Blocks []ModelBlock
}

type ModelBlock struct {
	ID, Label  string
	Title      string
	Pwd        string // as pwd_changed carries it, file://host/path; "" unknown
	Size       Size   // cells and cell pixels; zero when the backend reports none
	Foreground *Child // as process_changed carries it; nil when unknown
	Status     *TerminalProgramStatusResultRecord // the root record; nil with none
}
```

`NewModel` indexes sessions, windows and blocks by Rex id. A model never
changes once built.

`Tracker` keeps what Rex was last told: the last model, a signature and a
revision per session, the active window and session order last announced,
and the generation and process last reported per block. A session's
signature is its view and its `Hidden`. `NewTracker(owner, opts)` takes
`TrackerOptions`, which hc and tmux leave empty and Herdr sets (below). Its
methods:

- `Apply(m, exited)` takes the next model. The first one is only
  remembered. Each later one gives sessions whose signature changed a new
  revision and returns the events that turn the last model into `m`, in
  native Rex's order. `exited` reports whether the program of a block that
  left every session exited, with the child_exited to send, or nil when the
  backend sent it already.
- `ApplyUpdates(prev, updates, exited)` compares only the sessions supplied
  in model order. It shares the immutable indexes when all window and block
  IDs keep their positions. A stale base or a structural change leaves the
  tracker untouched so the caller can use `Apply`.
- `Bump(m, sid)` gives a session a new revision after a change the native
  side does not show, such as a zoom tmux has no room for.
- `View(m, sid)` is `session.view`: the model's windows with each block's
  owner from Common, and the session's revision.
- `ProcessChanged(sid, block, fg)` reports a foreground process found
  outside a refresh, once per change, with the next generation.
- `Destroying(sid)` marks a session that session.destroy is killing, so
  its blocks close without child_exited.
- `NoteActive`, `Rev`, `Alive`, `NextRev` and `Sessions` serve operations
  that announce an active window themselves or read revisions.

Events come back as `Events`, sent with `Send(srv)` once the backend has
let go of its own lock.

`ResolveTargets` and `CompleteTargets` answer target.resolve and
target.complete from a model, which they ask for once the request is valid,
and the server's clients. They follow native Rex: its reasons, such as
`"session:…" is a session ID, not a block` and `no window or block
matched`, its places (`in <session>` for a window, `window 2 of <session>`
for a block when the search spans sessions, the program for a client), and
its check that a context id is a full id of its kind. A window's `Focus` is
the block an empty block query means. All three backends use them; Herdr
builds the model from a snapshot it reads for the request.
`BootstrapTickets` issues the tickets for the blocks that the attached views
show.

## What each backend fills

| Field | tmux | hc | Herdr |
| --- | --- | --- | --- |
| session order | session id, then session.move | machine, name, then session.move | Herdr's workspace order |
| window order | window index | winOrd (session.move_window) | Herdr's tab order |
| `View` layers and layout | tmux layout; floats emulated | herdrex's own tree (layout doc) | `layout.export` tree |
| focus and zoom | tmux active pane and zoom, herdrex zooms | herdrex window state | Herdr focus, herdrex zooms |
| `ActiveWindow` | tmux active window or herdrex's pick | herdrex's pick | workspace active tab |
| `Title` | pane_title | terminal title | terminal_title |
| `Pwd` | pane_current_path, tmux host | cwd, the terminal's machine | foreground cwd or cwd |
| `Size` | pane size, cell size Common applied | zero | zero |
| `Foreground` | ps or pane process | hc foreground | the last pane.process_info read; see below |
| `Ancestors` | `Procs`, up to pane_pid | `Procs`, up to the terminal's pid | `Procs`, up to shell_pid |
| `Status` | OSC 7501 reports herdrex keeps | hc status | nil; see below |
| `Hidden` | "" | "" | a counter for native changes, excluding agent fields and directories |

## How the odd parts map in

**tmux floats.** A tmux pane cannot float, so herdrex gives a floating
block a tmux window of its own that names the window it floats over. The
conversion folds that window into its parent's `ModelWindow` as a floating
layer. The model never sees the extra tmux window. The orphan float that
docks into its parent's place (`AutoDockedPane`), the unpruned layout that
sizes the window (`FullLayout`), and each pane's own tmux window stay in
tmux's native index, which the operations use to address tmux.

**Herdr's layout.** The snapshot gives pane rectangles. A refresh reads
the split trees it needs with up to four concurrent `layout.export` calls.
A change in focus alone can reuse an unzoomed tree with the same pane
rectangles. If the export disagrees with its snapshot on focus, zoom or
pane membership, the next refresh retries it. A transient error keeps the
last tree. A missing tab is left out.

`session.view` still reads every tree of its session fresh. A window's
blocks are its tiled panes in snapshot order, then its floating ones.
Its `Focus` is the pane the snapshot names focused, or none.

`session.bootstrap` uses one snapshot for the list and all restored
sessions. While subscribed, a known session missing from the snapshot
triggers one refresh for the whole request. The restored sessions share
the four-worker limit for live layout exports and keep the requested
order, skipping repeated and unknown IDs.

For a single block, Herdr checks membership against its workspace in the
snapshot and a fresh export of just its tab. An attached terminal reports
its PTY size. Other size queries can use the snapshot rectangle while the
event subscription is active and the snapshot covers the last reported
change. Attaching and detaching still read the layout directly from Herdr.

**Herdr's revisions.** Each refresh compares the workspace, tabs, pane
metadata and layout with the previous snapshot. The workspace's `Hidden`
counter advances on changes to those fields, including native focus flags
that Rex leaves out of the view. Directory and agent changes have their
own events and leave the counter alone.

The bridge reuses immutable sessions when their model inputs are unchanged.
When session IDs keep their order, it tries `ApplyUpdates` for the changed
workspaces, falling back to a full diff if a window or block moved, appeared
or disappeared.
An agent report alone can reuse the whole model and still send a status
event. Changes to foreground processes and local revision bumps invalidate
the cached model. Floating layers and dual zoom also require rebuilding it.

**hc's machines.** One hc backend may show several machines. Each block's
`Pwd` names its own machine, remote session labels keep their `@machine/`
prefix, and the scope filter stays in hc's conversion. The model has no
machine field. Nothing shared reads one.

## Fields that do not fit, and how they are handled

- **Owners.** The server's claims decide them, and operations announce
  `block_owner_changed`. The model leaves them out, and `View` adds them.
- **Program status changes.** tmux hears each OSC 7501 report as it comes
  and sends it at once, even when it changes nothing, as Rex does. So the
  shared diff never compares `Status`. The model carries it for the events
  that introduce a block. hc and Herdr poll their status and keep their
  status diffs on top of `Apply`: after the events `Apply` returns, each
  compares each block's status with the last list's or snapshot's and sends
  program_status_changed or program_status_removed (reason `foreground`),
  and a desktop notification when the state turns to one that needs
  attention. The two compare different native values (hc's status record,
  Herdr's agent state), so they share only `StatusAttention`. Herdr leaves
  `Status` nil, since it never sent a block's status when the block came.
- **When a process counts as changed.** The diff compares the foreground's
  pid, name, directory and executable paths. Native Rex reports a shell that
  only changed directory again: after cd /usr it sent pwd_changed, then
  process_changed with the next generation, the same pid and cwd /usr. Argv0
  counts only against what was last reported, so a ps read that adds an argv0
  to the same process makes no event in a refresh.
  Herdr's snapshot has no foreground. A refresh reads pane.process_info for
  each pane whose title or directory changed, before it takes its lock, and
  `Foreground` is the last read; `WatchForegrounds` reads the rest and calls
  `ProcessChanged`.
- **A process's paths and ancestors.** Native Rex names a foreground's
  `path` (symlinks resolved), its `invoked_path` and its `ancestors` up to
  the process the terminal started: btop's were
  /opt/homebrew/Cellar/btop/1.4.8/bin/btop, /opt/homebrew/bin/btop and
  [zsh, login]. Rex starts login, and tmux, hc and Herdr start the shell,
  so their chains end at the shell, and a shell in the foreground has none.
  `Procs` reads them for a process on this machine, caching by pid and root
  and verifying the start time, parent and kernel name of the process and its
  ancestors before reusing a cached entry, and only a process that descends
  from the block's root and has the name the backend gave gets them; so a
  reused pid misses the cache while a refresh that finds the same process
  avoids re-resolving paths or walking ancestors. `ModelBlock.Ancestors`
  carries them; they never make a process count as changed. A remote tmux, hc
  machine or Herdr leaves all three out. An ancestor's `cwd`, which native
  Rex names, is left out: macOS gives no other process's directory without
  libproc. Linux keeps no invoked path, so it is left out there.
- **Who set a title or directory.** Native Rex names the process that set
  it as the `owner` of title_changed and pwd_changed: after a printf of a
  title and cd /usr in zsh, both named zsh's pid. No backend knows which
  process wrote the escape, so the tracker names the block's foreground,
  which is the shell in both cases, and leaves the owner out with none.
- **Exit status.** tmux reports exit code 0. hc asks hc for the exit code
  of each terminal the new list lacks, in parallel and before it takes its
  lock, and its `exited` only looks the answers up. Herdr sends child_exited
  when `pane_exited` comes, so its `exited` returns nil for a pane that
  exited.
  A session destroyed on request sends no child_exited, as native Rex sends
  only block_closed and session_destroyed for session.destroy: hc and tmux
  call `Destroying` before they kill it, and the model that lacks it closes
  its blocks without asking `exited`.
- **Herdr's form (`TrackerOptions`).** block_created and block_closed name
  only the block, for every backend, as native Rex sent them for a new
  split, an exited program and a destroyed session. Herdr's bridge also
  named the creator, flavor, label and reason, which native Rex does not.
  `BridgeOrder` keeps the order Herdr's bridge gave the
  changes one refresh finds together: blocks whose program exited close
  first, and closed windows and the active window come before the session's
  label and closed blocks. Native Rex sends one change at a time, so this
  order is untested against it. `ChangesOnly` reports a block's process only
  as it changes: a block of the first model has no process reported, so
  Herdr's first read is generation 1, and a refresh compares a process with
  the one last reported, which `ProcessChanged` may have sent since. A
  block that joins a session reports its title and directory there all the
  same, as native Rex does for a new split and a moved window.
- **A moved block's process.** A session that a block joins hears of its
  process with the next generation, as native Rex does: after
  session.transfer_window of a block at generation 3, the session it joined
  got process_changed at generation 4 for the same process. This holds with
  `ChangesOnly` too.
- **Revisions.** tmux, hc and Herdr number revisions from the clock and
  raise them on every change. Herdr's bridge started each session at one
  shared number before it moved to the tracker.

## What stays in each backend

- **tmux:** `Resolve` into its native index (`World`), floats and orphan
  docking, window sizes and native client arbitration, the ps foreground
  cache, OSC 7501 status and notifications, and the ops.
- **hc:** `Resolve` into its native `World`, the sessions whose last
  window session.transfer_window moved away (native Rex keeps such a
  session, with no windows, until session.destroy; hc has no terminals to
  derive it from, so herdrex keeps it in memory until it has terminals
  again or is destroyed), the layout tree and its
  document, born times that keep new panes in place across a stale list,
  custom session labels, exit-code queries, the status diff and
  notifications, and the machine scope.
- **Herdr:** float and zoom maps, the layout cache above, the process
  reads, `pane_exited`, and the agent status diff.
