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
and the generation and process last reported per block. Its methods:

- `Apply(m, exited)` takes the next model. The first one is only
  remembered. Each later one gives sessions whose view changed a new
  revision and returns the events that turn the last model into `m`, in
  native Rex's order. `exited` gives the child_exited of a block that left
  every session.
- `Bump(m, sid)` gives a session a new revision after a change the native
  side does not show, such as a zoom tmux has no room for.
- `View(m, sid)` is `session.view`: the model's windows with each block's
  owner from Common, and the session's revision.
- `ProcessChanged(sid, block, fg)` reports a foreground process found
  outside a refresh, once per change, with the next generation.
- `NoteActive`, `Rev`, `Alive`, `NextRev` and `Sessions` serve operations
  that announce an active window themselves or read revisions.

Events come back as `Events`, sent with `Send(srv)` once the backend has
let go of its own lock.

`ResolveTargets` and `CompleteTargets` answer target.resolve and
target.complete from a model, which they ask for once the request is valid,
and the server's clients. A window's `Focus` is the block an empty block
query means. `BootstrapTickets` issues the tickets for the blocks that the
attached views show.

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
| `Foreground` | ps or pane process | hc foreground | nil; see below |
| `Status` | OSC 7501 reports herdrex keeps | hc status | agent status |

## How the odd parts map in

**tmux floats.** A tmux pane cannot float, so herdrex gives a floating
block a tmux window of its own that names the window it floats over. The
conversion folds that window into its parent's `ModelWindow` as a floating
layer. The model never sees the extra tmux window. The orphan float that
docks into its parent's place (`AutoDockedPane`), the unpruned layout that
sizes the window (`FullLayout`), and each pane's own tmux window stay in
tmux's native index, which the operations use to address tmux.

**Herdr's layout.** Herdr owns the layout, and its snapshot gives only pane
rectangles. The tree needs `layout.export` for each tab, which `session.view`
already calls. To convert at refresh, herdr can keep each tab's tree and
fetch it again only when the tab's rectangles, focus or zoom change.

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
  that introduce a block. hc and Herdr poll their status. hc keeps its
  status diff and notification on top of `Apply`: after the events `Apply`
  returns, it compares each terminal's hc status with the last list's and
  sends program_status_changed or program_status_removed (reason
  `foreground`), and a desktop notification when the state turns to one
  that needs attention. Herdr can do the same.
- **When a process counts as changed.** The diff compares the foreground's
  pid and name. Argv0 counts only against what was last reported, so a ps
  read that adds an argv0 to the same process makes no event in a refresh.
  Herdr's snapshot has no foreground. It leaves `Foreground` nil and calls
  `ProcessChanged` after its process query, as it does now.
- **Exit status.** tmux reports exit code 0. hc asks hc for the exit code
  of each terminal the new list lacks, in parallel and before it takes its
  lock, and its `exited` only looks the answers up. Herdr learns it from
  `pane_exited`. So `Apply` takes the backend's `exited` function.
- **block_created and block_closed details.** Native Rex names the
  creator, flavor, label and close reason, and Herdr sends them. tmux and hc
  send only the block id, which the tmux pin holds. The tracker sends the
  id only until a switch for the full form comes with Herdr.
- **A moved block's process.** A session that a block joins hears of its
  process even when the block has a generation already. Native Rex does
  this: after session.transfer_window of a block at generation 3, the
  session it joined got process_changed at generation 4 for the same
  process. The tracker sends it with the generation the block has. Before
  it moved to the tracker, hc sent it only while the block's generation
  was 1, as Herdr still does.
- **Revisions.** tmux and hc number revisions from the clock and raise
  them on every change. Herdr starts each session at one shared number. The
  tracker numbers them as tmux and hc do.

## What stays in each backend

- **tmux:** `Resolve` into its native index (`World`), floats and orphan
  docking, window sizes and native client arbitration, the ps foreground
  cache, OSC 7501 status and notifications, and the ops.
- **hc:** `Resolve` into its native `World`, the layout tree and its
  document, born times that keep new panes in place across a stale list,
  custom session labels, exit-code queries, the status diff and
  notifications, and the machine scope.
- **Herdr:** float and zoom maps, the layout cache above, the process
  query, `pane_exited`, and the agent status diff.
