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
	p := &Procs{Describe: func(pid int) (util.ProcessInfo, error) {
		reads++
		d, ok := tree[pid]
		if !ok {
			return d, util.ErrNoForeground
		}
		return d, nil
	}}
	fg := &Child{PID: 2614, UserID: 501, Name: "btop"}
	anc := p.Fill(fg, 2522)
	raw, _ := json.Marshal(ProcessChanged{Generation: 4, Foreground: fg, Ancestors: anc})
	want := `{"generation":4,"foreground":{"pid":2614,"user_id":501,"name":"btop","path":"/opt/homebrew/Cellar/btop/1.4.8/bin/btop","invoked_path":"/opt/homebrew/bin/btop"},"ancestors":[` +
		`{"pid":2523,"user_id":501,"user":` + string(mustJSON(userName(501))) + `,"name":"zsh","path":"/bin/zsh","invoked_path":"/bin/zsh"},` +
		`{"pid":2522,"user_id":0,"user":` + string(mustJSON(userName(0))) + `,"name":"login","path":"/usr/bin/login"}]}`
	if string(raw) != want {
		t.Fatalf("process_changed:\n got %s\nwant %s", raw, want)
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
