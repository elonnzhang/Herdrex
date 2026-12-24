package backend

// A Model is a backend's state in Rex's terms at one moment: its sessions in
// Rex's order, their windows and blocks. A backend converts its native state
// into one; the Tracker, the view and target resolution read nothing else.
// docs/rex-model.md says which backend fills what. A model never changes once
// NewModel has built it.
type Model struct {
	Sessions []ModelSession

	sessions map[string]int    // session id -> index
	windows  map[string][2]int // window id -> session, window index
	blocks   map[string][3]int // block id -> session, window, block index
}

// ModelSession is one Rex session.
type ModelSession struct {
	ID, Label string
	// ActiveWindow is the window the view names active, or "" when the
	// session has none.
	ActiveWindow string
	Windows      []ModelWindow
	// Hidden is native state that the view leaves out but whose change still
	// gives the session a new view revision, or "".
	Hidden string
}

// ModelWindow is one Rex window: the view's window, without block owners,
// which View adds, and the state of each of its blocks.
type ModelWindow struct {
	View WindowInfo
	// Focus is the block that a key sent to the window with no block goes
	// to: its focused block or, when the view names none, its first.
	Focus  string
	Blocks []ModelBlock // tiled blocks in layout order, then floating ones back to front
}

// ID is the window's Rex id.
func (w *ModelWindow) ID() string { return Val(w.View.WindowID) }

// Label is the window's label.
func (w *ModelWindow) Label() string { return Val(w.View.Label) }

// ModelBlock is one block's terminal state, as its events report it.
type ModelBlock struct {
	ID    string
	Label string
	// Kind is what the block is; the zero Kind is a shell.
	Kind  Kind
	Title string
	// Pwd is the directory as pwd_changed carries it, file://host/path, or ""
	// when it is not known.
	Pwd string
	// Size is the block's size; zero when the backend reports none.
	Size Size
	// Foreground is the foreground process as process_changed carries it, or
	// nil when it is not known.
	Foreground *Child
	// Ancestors are the foreground's ancestors, from its parent up to the
	// block's root process, as process_changed carries them, or nil when
	// they are not known. They never make a process count as changed.
	Ancestors []Process
	// Status is the root program_status record, or nil when there is none.
	Status *TerminalProgramStatusResultRecord
}

// NewModel indexes sessions by their Rex ids.
func NewModel(sessions []ModelSession) *Model {
	m := &Model{Sessions: sessions, sessions: map[string]int{}, windows: map[string][2]int{}, blocks: map[string][3]int{}}
	for si, s := range sessions {
		m.sessions[s.ID] = si
		for wi, w := range s.Windows {
			m.windows[w.ID()] = [2]int{si, wi}
			for bi, b := range w.Blocks {
				m.blocks[b.ID] = [3]int{si, wi, bi}
			}
		}
	}
	return m
}

// Session returns the session of id, or nil.
func (m *Model) Session(id string) *ModelSession {
	if i, ok := m.sessions[id]; ok {
		return &m.Sessions[i]
	}
	return nil
}

// Window returns the window of id and its session, or nils.
func (m *Model) Window(id string) (*ModelSession, *ModelWindow) {
	if i, ok := m.windows[id]; ok {
		s := &m.Sessions[i[0]]
		return s, &s.Windows[i[1]]
	}
	return nil, nil
}

// Block returns the block of id with its session and window, or nils.
func (m *Model) Block(id string) (*ModelSession, *ModelWindow, *ModelBlock) {
	if i, ok := m.blocks[id]; ok {
		s := &m.Sessions[i[0]]
		w := &s.Windows[i[1]]
		return s, w, &w.Blocks[i[2]]
	}
	return nil, nil, nil
}
