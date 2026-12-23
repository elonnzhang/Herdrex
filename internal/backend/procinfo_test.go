package backend

import (
	"encoding/json"
	"testing"

	"github.com/elonnzhang/herdrex/pkg/util"
)

// Procs fills a foreground's paths and ancestors up to the block's root
// process, as native Rex reported btop: path
// /opt/homebrew/Cellar/btop/1.4.8/bin/btop, invoked_path
// /opt/homebrew/bin/btop, ancestors [zsh 2523, login 2522], where login is
// the process the terminal started. It reads each process once.
func TestProcsFill(t *testing.T) {
	tree := map[int]util.ProcessInfo{
		2614: {PPID: 2523, UID: 501, Name: "btop", Path: "/opt/homebrew/Cellar/btop/1.4.8/bin/btop", InvokedPath: "/opt/homebrew/bin/btop"},
		2523: {PPID: 2522, UID: 501, Name: "zsh", Path: "/bin/zsh", InvokedPath: "/bin/zsh"},
		2522: {PPID: 1, UID: 0, Name: "login", Path: "/usr/bin/login"},
		77:   {PPID: 1, UID: 501, Name: "orphan"},
	}
	reads := 0
	p := &Procs{
		Identify: func(pid int) (util.ProcessID, error) {
			d, ok := tree[pid]
			if !ok {
				return util.ProcessID{}, util.ErrNoForeground
			}
			return d.ID(), nil
		},
		Describe: func(pid int) (util.ProcessInfo, error) {
			reads++
			d, ok := tree[pid]
			if !ok {
				return d, util.ErrNoForeground
			}
			return d, nil
		},
	}
	fg := &Child{PID: 2614, UserID: 501, Name: "btop"}
	anc := p.Fill(fg, 2522)
	raw, _ := json.Marshal(ProcessChanged{Generation: 4, Foreground: fg, Ancestors: anc})
	want := `{"generation":4,"foreground":{"pid":2614,"user_id":501,"name":"btop","path":"/opt/homebrew/Cellar/btop/1.4.8/bin/btop","invoked_path":"/opt/homebrew/bin/btop"},"ancestors":[` +
		`{"pid":2523,"user_id":501` + userField(501) + `,"name":"zsh","path":"/bin/zsh","invoked_path":"/bin/zsh"},` +
		`{"pid":2522,"user_id":0` + userField(0) + `,"name":"login","path":"/usr/bin/login"}]}`
	if string(raw) != want {
		t.Fatalf("process_changed:\n got %s\nwant %s", raw, want)
	}
	// Verify omitempty when user lookup fails (e.g. non-existent UID on Linux CI).
	unknownUID := 999999
	if userName(unknownUID) == nil {
		rawUnknown, _ := json.Marshal(Process{PID: 99, UserID: int64(unknownUID), User: userName(unknownUID), Name: "sh"})
		if got, wantUnknown := string(rawUnknown), `{"pid":99,"user_id":999999,"name":"sh"}`; got != wantUnknown {
			t.Fatalf("unknown uid marshal:\n got %s\nwant %s", got, wantUnknown)
		}
	}
	n := reads
	p.Fill(&Child{PID: 2614, Name: "btop"}, 2522)
	if reads != n {
		t.Fatalf("a second Fill of the same process read %d more", reads-n)
	}
	// A process that does not descend from the root, such as a reused pid,
	// gets nothing; the root itself gets its paths and no ancestors.
	orphan := &Child{PID: 77, Name: "orphan"}
	if anc := p.Fill(orphan, 2522); anc != nil || orphan.Path != nil {
		t.Fatalf("orphan = %+v, ancestors %+v", orphan, anc)
	}
	// Nor does a pid whose process has another name.
	reused := &Child{PID: 2614, Name: "vim"}
	if anc := p.Fill(reused, 2522); anc != nil || reused.Path != nil {
		t.Fatalf("reused = %+v, ancestors %+v", reused, anc)
	}
	login := &Child{PID: 2522, Name: "login"}
	if anc := p.Fill(login, 2522); anc != nil || Val(login.Path) != "/usr/bin/login" {
		t.Fatalf("root = %+v, ancestors %+v", login, anc)
	}
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

func userField(uid int) string {
	if u := userName(uid); u != nil {
		return `,"user":` + string(mustJSON(u))
	}
	return ""
}

// When a PID is reused by another process with the same name (or an ancestor
// changes), Procs invalidates the cached entry instead of returning stale
// paths and ancestors.
func TestProcsFillPIDReuse(t *testing.T) {
	for _, withIdentify := range []bool{true, false} {
		name := "describe_only"
		if withIdentify {
			name = "with_identify"
		}
		t.Run(name, func(t *testing.T) {
			tree := map[int]util.ProcessInfo{
				2522: {PPID: 1, UID: 0, Start: 800, Name: "login", Path: "/usr/bin/login"},
				2523: {PPID: 2522, UID: 501, Start: 900, Name: "zsh", Path: "/bin/zsh", InvokedPath: "/bin/zsh"},
				2600: {PPID: 2523, UID: 501, Start: 950, Name: "bash", Path: "/bin/bash", InvokedPath: "/bin/bash"},
				2614: {PPID: 2523, UID: 501, Start: 1000, Name: "btop", Path: "/opt/homebrew/Cellar/btop/1.4.8/bin/btop", InvokedPath: "/opt/homebrew/bin/btop"},
			}
			describes := 0
			p := &Procs{Describe: func(pid int) (util.ProcessInfo, error) {
				describes++
				d, ok := tree[pid]
				if !ok {
					return d, util.ErrNoForeground
				}
				return d, nil
			}}
			if withIdentify {
				p.Identify = func(pid int) (util.ProcessID, error) {
					d, ok := tree[pid]
					if !ok {
						return util.ProcessID{}, util.ErrNoForeground
					}
					return d.ID(), nil
				}
			}

			// Initial read caches 2614 -> [2523, 2522].
			fg := &Child{PID: 2614, Name: "btop"}
			anc := p.Fill(fg, 2522)
			if Val(fg.Path) != "/opt/homebrew/Cellar/btop/1.4.8/bin/btop" || Val(fg.InvokedPath) != "/opt/homebrew/bin/btop" || len(anc) != 2 {
				t.Fatalf("initial = %+v, ancestors %+v", fg, anc)
			}
			if withIdentify {
				n := describes
				p.Fill(&Child{PID: 2614, Name: "btop"}, 2522)
				if describes != n {
					t.Fatalf("cache hit called Describe %d times, want 0", describes-n)
				}
			}

			// PID 2614 reused with same name "btop", new start time, new paths and new parent 2600.
			tree[2614] = util.ProcessInfo{PPID: 2600, UID: 501, Start: 2000, Name: "btop", Path: "/opt/homebrew/Cellar/btop/1.4.9/bin/btop", InvokedPath: "/usr/local/bin/btop"}
			fg = &Child{PID: 2614, Name: "btop", Cwd: Ptr("/usr")}
			anc = p.Fill(fg, 2522)
			if Val(fg.Path) != "/opt/homebrew/Cellar/btop/1.4.9/bin/btop" || Val(fg.InvokedPath) != "/usr/local/bin/btop" {
				t.Fatalf("reused pid paths = %q / %q, want 1.4.9 / /usr/local/bin/btop", Val(fg.Path), Val(fg.InvokedPath))
			}
			if len(anc) != 3 || anc[0].PID != 2600 || anc[1].PID != 2523 || anc[2].PID != 2522 {
				t.Fatalf("reused pid ancestors = %+v, want [2600 2523 2522]", anc)
			}

			// Intermediate ancestor 2600 reparented to 1 breaks descent from 2522.
			a2600 := tree[2600]
			a2600.PPID = 1
			tree[2600] = a2600
			fg = &Child{PID: 2614, Name: "btop"}
			if anc := p.Fill(fg, 2522); anc != nil || fg.Path != nil || fg.InvokedPath != nil {
				t.Fatalf("reparented ancestor: fg = %+v, ancestors %+v, want empty", fg, anc)
			}

			// PID 2614 reused by an unrelated process with the same name outside the terminal.
			tree[2614] = util.ProcessInfo{PPID: 1, UID: 501, Start: 3000, Name: "btop", Path: "/usr/local/bin/btop"}
			fg = &Child{PID: 2614, Name: "btop"}
			if anc := p.Fill(fg, 2522); anc != nil || fg.Path != nil || fg.InvokedPath != nil {
				t.Fatalf("unrelated reused pid: fg = %+v, ancestors %+v, want empty", fg, anc)
			}

			// Negative cache entry also invalidates when PID 2614 is later reused inside the terminal.
			tree[2614] = util.ProcessInfo{PPID: 2523, UID: 501, Start: 4000, Name: "btop", Path: "/usr/local/bin/btop"}
			fg = &Child{PID: 2614, Name: "btop"}
			anc = p.Fill(fg, 2522)
			if Val(fg.Path) != "/usr/local/bin/btop" || len(anc) != 2 || anc[0].PID != 2523 || anc[1].PID != 2522 {
				t.Fatalf("reused after negative cache: fg = %+v, ancestors %+v", fg, anc)
			}
		})
	}
}
