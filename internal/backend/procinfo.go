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
// It reads a process once, the first time a pid and name pair is asked
// about, so a refresh that finds the same process reads nothing.
type Procs struct {
	// Describe reads a process; util.Describe when nil. Tests stub it.
	Describe func(pid int) (util.ProcessInfo, error)

	mu    sync.Mutex
	cache map[procKey]procInfo
}

type procKey struct {
	pid, root int64
	name      string
}

type procInfo struct {
	path, invoked *string
	ancestors     []Process
}

// Fill sets fg's path and invoked path and returns its ancestors, from its
// parent up to and including root, the process the block's terminal
// started. It fills nothing for a process that is not root and does not
// descend from it, such as one whose pid was reused. fg may be nil.
func (p *Procs) Fill(fg *Child, root int64) []Process {
	if fg == nil || fg.PID <= 0 {
		return nil
	}
	k := procKey{fg.PID, root, fg.Name}
	p.mu.Lock()
	info, ok := p.cache[k]
	p.mu.Unlock()
	if !ok {
		info = p.read(fg.PID, root, fg.Name)
		p.mu.Lock()
		if p.cache == nil || len(p.cache) > 4096 {
			p.cache = map[procKey]procInfo{}
		}
		p.cache[k] = info
		p.mu.Unlock()
	}
	fg.Path, fg.InvokedPath = info.path, info.invoked
	return info.ancestors
}

func (p *Procs) read(pid, root int64, name string) procInfo {
	describe := p.Describe
	if describe == nil {
		describe = util.Describe
	}
	d, err := describe(int(pid))
	if err != nil || !sameName(d.Name, name) {
		return procInfo{}
	}
	info := procInfo{path: Optional(d.Path), invoked: Optional(d.InvokedPath)}
	if pid == root {
		return info
	}
	var chain []Process
	for ppid := d.PPID; len(chain) < maxAncestors; {
		if ppid <= 1 || root <= 0 {
			return procInfo{}
		}
		a, err := describe(ppid)
		if err != nil {
			return procInfo{}
		}
		chain = append(chain, Process{
			PID: int64(ppid), UserID: int64(a.UID), User: userName(a.UID), Name: a.Name,
			Path: Optional(a.Path), InvokedPath: Optional(a.InvokedPath),
		})
		if int64(ppid) == root {
			info.ancestors = chain
			return info
		}
		ppid = a.PPID
	}
	return procInfo{}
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
