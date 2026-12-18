// Package registry records the herdrex bridges running on this machine, so
// that `herdrex ls` and `herdrex stop` and the Rex plugin can find them. Each
// running bridge writes one JSON file named after its pid in Dir and removes
// it when it stops. A bridge that was killed leaves its file behind; List
// skips and removes files whose process is gone.
package registry

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Record is one running bridge.
type Record struct {
	PID         int       `json:"pid"`
	Version     string    `json:"version"`
	Exe         string    `json:"exe,omitempty"`         // binary path that started this bridge
	StartedAt   time.Time `json:"started_at"`
	URLs        []string  `json:"urls"`                  // where Rex reaches it, first the one to hand out
	Backend     Backend   `json:"backend,omitempty"`     // "" / "herdr" for legacy Herdr, "hc" for herdr-core, "tmux" for tmux
	HerdrSocket string    `json:"herdr_socket"`          // the Herdr/hc/tmux target; for ssh, the forwarded/remote one
	SSHHost     string    `json:"ssh_host,omitempty"`    // --remote: [USER@]HOST[:PORT][/SOCKET]
	Daemon      bool      `json:"daemon"`                // true for background (--daemon), false for foreground
	Temporary   bool      `json:"temporary,omitempty"`   // --new: the server goes away with the bridge
	OwnsServer  bool      `json:"owns_server,omitempty"` // --new or --start: stopping the bridge stops its server
	AllowUntil  time.Time `json:"allow_until,omitempty"` // --allow-for: absolute expiry of LAN admission
	Log         string    `json:"log,omitempty"`         // --daemon: its log file
	Args        []string  `json:"args,omitempty"`        // --daemon: normalized CLI args to restart this bridge
}

// Backend support backend
type Backend string

const (
	BackendLegacy Backend = "" // same as BackendHerdr, but the empty string is what older bridges wrote
	BackendHerdr  Backend = "herdr"
	BackendHC     Backend = "hc"
	BackendTmux   Backend = "tmux"
)

// Dir is where the records are: $XDG_STATE_HOME/herdrex/bridges, or
// ~/.local/state/herdrex/bridges.
func Dir() (string, error) {
	state := os.Getenv("XDG_STATE_HOME")
	if state == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		state = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(state, "herdrex", "bridges"), nil
}

// Write records r in dir, replacing what the same pid recorded, and returns
// the function that removes it. The file is written whole and renamed into
// place, so List never reads half of one.
func Write(dir string, r Record) (remove func(), err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, strconv.Itoa(r.PID)+".json")
	tmp, err := os.CreateTemp(dir, ".record-*")
	if err != nil {
		return nil, err
	}
	_, werr := tmp.Write(append(b, '\n'))
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr); err != nil {
		os.Remove(tmp.Name())
		return nil, err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return nil, err
	}
	return func() { os.Remove(path) }, nil
}

// alive reports whether pid is a running herdrex. A killed bridge leaves its
// record, and the system may give its pid to another program, so the
// program's name must be herdrex too.
var alive = defaultAlive

func defaultAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil {
		return false
	}
	out, err := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(pid)).Output()
	return err == nil && filepath.Base(strings.TrimSpace(string(out))) == "herdrex"
}

// All yields the records in dir of bridges that still run, oldest first.
// It removes the records of processes that are gone. A missing dir yields
// nothing.
func All(dir string) iter.Seq[Record] {
	return func(yield func(Record) bool) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		var out []Record
		for _, e := range entries {
			name := e.Name()
			if !strings.HasSuffix(name, ".json") || strings.HasPrefix(name, ".") {
				continue
			}
			path := filepath.Join(dir, name)
			b, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			var r Record
			if json.Unmarshal(b, &r) != nil || strconv.Itoa(r.PID)+".json" != name {
				continue
			}
			// Normalize records written by older herdrex binaries before daemon/owns_server existed.
			if r.Log != "" {
				r.Daemon = true
			}
			if r.Temporary {
				r.OwnsServer = true
			}
			if !alive(r.PID) {
				os.Remove(path)
				continue
			}
			out = append(out, r)
		}
		slices.SortFunc(out, func(a, b Record) int {
			return cmp.Or(a.StartedAt.Compare(b.StartedAt), cmp.Compare(a.PID, b.PID))
		})
		for _, r := range out {
			if !yield(r) {
				return
			}
		}
	}
}

// Find returns the running bridge with pid.
func Find(dir string, pid int) (Record, bool) {
	for r := range All(dir) {
		if r.PID == pid {
			return r, true
		}
	}
	return Record{}, false
}

// Stop asks the bridge with pid to stop, as Ctrl+C would, so that it
// cleans up, and waits up to wait for it to exit. Only a pid that has a
// record can be stopped, so Stop never signals an unrelated process.
func Stop(dir string, pid int, wait time.Duration) error {
	if _, ok := Find(dir, pid); !ok {
		return fmt.Errorf("no herdrex bridge runs as pid %d", pid)
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		return fmt.Errorf("stop pid %d: %w", pid, err)
	}
	deadline := time.Now().Add(wait)
	for alive(pid) {
		if time.Now().After(deadline) {
			return fmt.Errorf("pid %d still runs %s after SIGTERM", pid, wait)
		}
		time.Sleep(50 * time.Millisecond)
	}
	return nil
}
