package backend

import (
	"os/user"
	"strconv"
	"strings"
	"sync"

	"github.com/elonnzhang/herdrex/pkg/util"
)

// LocalUser is the name of the user herdrex runs as, which process_changed
// names next to the user ID of a process on this machine, or nil when it
// cannot be looked up.
var LocalUser = sync.OnceValue(func() *string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return &u.Username
	}
	return nil
})

// maxAncestors bounds the walk from a foreground process to its block's
// root process; a longer chain is not a terminal's, and is left out.
const maxAncestors = 16

// Procs fills in what native Rex says of a local foreground process besides
// what a backend reads each tick: the path of its executable, the path it
// was started through, and its ancestors up to the block's root process.
// It caches each read by pid and root and checks the process's identity
// (start time, parent and kernel name) on reuse, so a refresh that finds the
// same process avoids resolving paths or walking ancestors while a reused pid
// misses the cache.
type Procs struct {
	// Describe reads a process; util.Describe when nil. Tests stub it.
	Describe func(pid int) (util.ProcessInfo, error)
	// Identify reads a process's identity for cache validation; util.Identify
	// when both Identify and Describe are nil, or Describe(pid).ID() when only
	// Describe is stubbed.
	Identify func(pid int) (util.ProcessID, error)

	mu    sync.Mutex
	cache map[procKey]procEntry
}

type procKey struct {
	pid, root int64
}

type procStep struct {
	pid int64
	id  util.ProcessID
}

type procEntry struct {
	fg        util.ProcessID
	chain     []procStep
	path      *string
	invoked   *string
	ancestors []Process
}

// Fill sets fg's path and invoked path and returns its ancestors, from its
// parent up to and including root, the process the block's terminal
// started. It fills nothing for a process that is not root and does not
// descend from it, such as one whose pid was reused. fg may be nil.
func (p *Procs) Fill(fg *Child, root int64) []Process {
	if fg == nil || fg.PID <= 0 {
		return nil
	}
	fg.Path, fg.InvokedPath = nil, nil
	k := procKey{fg.PID, root}
	fgID, err := p.identify(int(fg.PID))
	if err != nil || !sameName(fgID.Name, fg.Name) {
		if err != nil {
			p.mu.Lock()
			delete(p.cache, k)
			p.mu.Unlock()
		}
		return nil
	}
	p.mu.Lock()
	entry, ok := p.cache[k]
	p.mu.Unlock()
	if ok {
		ok = p.valid(entry, fgID)
	}
	if !ok {
		var cacheable bool
		entry, cacheable = p.read(fg.PID, root, fg.Name)
		if cacheable {
			p.mu.Lock()
			if p.cache == nil || len(p.cache) > 4096 {
				p.cache = map[procKey]procEntry{}
			}
			p.cache[k] = entry
			p.mu.Unlock()
		}
	}
	fg.Path, fg.InvokedPath = entry.path, entry.invoked
	return entry.ancestors
}

func (p *Procs) identify(pid int) (util.ProcessID, error) {
	if p.Identify != nil {
		return p.Identify(pid)
	}
	if p.Describe != nil {
		d, err := p.Describe(pid)
		return d.ID(), err
	}
	return util.Identify(pid)
}

func (p *Procs) describe(pid int) (util.ProcessInfo, error) {
	if p.Describe != nil {
		return p.Describe(pid)
	}
	return util.Describe(pid)
}

func (p *Procs) valid(entry procEntry, fgID util.ProcessID) bool {
	if entry.fg != fgID {
		return false
	}
	for _, step := range entry.chain {
		id, err := p.identify(int(step.pid))
		if err != nil || id != step.id {
			return false
		}
	}
	return true
}

func (p *Procs) read(pid, root int64, name string) (procEntry, bool) {
	d, err := p.describe(int(pid))
	if err != nil || !sameName(d.Name, name) {
		return procEntry{}, false
	}
	entry := procEntry{fg: d.ID(), path: Optional(d.Path), invoked: Optional(d.InvokedPath)}
	if pid == root {
		return entry, true
	}
	var steps []procStep
	var chain []Process
	for ppid := d.PPID; len(chain) < maxAncestors; {
		if ppid <= 1 || root <= 0 {
			return procEntry{fg: d.ID(), chain: steps}, true
		}
		a, err := p.describe(ppid)
		if err != nil {
			return procEntry{}, false
		}
		steps = append(steps, procStep{pid: int64(ppid), id: a.ID()})
		chain = append(chain, Process{
			PID: int64(ppid), UserID: int64(a.UID), User: userName(a.UID), Name: a.Name,
			Path: Optional(a.Path), InvokedPath: Optional(a.InvokedPath),
		})
		if int64(ppid) == root {
			entry.chain = steps
			entry.ancestors = chain
			return entry, true
		}
		ppid = a.PPID
	}
	return procEntry{fg: d.ID(), chain: steps}, true
}

// sameName is whether comm, the system's name for a process, which macOS
// cuts to 16 bytes and Linux to 15, names the process a backend calls name.
func sameName(comm, name string) bool {
	return comm == name || len(comm) >= 15 && strings.HasPrefix(name, comm)
}

// userName is the name of user uid, or nil when it cannot be looked up.
func userName(uid int) *string {
	if u, err := user.LookupId(strconv.Itoa(uid)); err == nil && u.Username != "" {
		return &u.Username
	}
	return nil
}
