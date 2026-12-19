package tmux

import (
	"reflect"
	"testing"
)

// The rows are from psForegrounds on macOS, with btop, Claude Code
// 2.1.353 (whose name is its version), pi (node run through a mise shim) and
// mo status (a bash script) in the foreground of ttys033, ttys030, ttys041
// and ttys034, a shell waiting behind each, and a Linux vim on pts/3.
const psRows = `    1     0 ??       launchd
51540 51543 ttys030  zsh
51543 51543 ttys030  2.1.353
51600 51606 ttys041  sh
51606 51606 ttys041  node
51800 51805 ttys033  bash
51805 51805 ttys033  btop
51930 51940 ttys034  sh
51940 51940 ttys034  bash
51941 51940 ttys034  sleep
 7000  7000 pts/3    vim
 7100  7100 ttys050  Google Chrome He
--herdrex-ps--
    1 /sbin/launchd
51540 -zsh
51543 claude
51600 /bin/sh
51606 pi
51800 /bin/bash
51805 btop
51930 sh
51940 /bin/bash /opt/homebrew/bin/mo status
51941 sleep 1
 7000 vim notes.txt
`

func TestParseForegrounds(t *testing.T) {
	got := parseForegrounds(psRows)
	want := map[string]Foreground{
		"/dev/ttys030": {PID: 51543, Name: "2.1.353", Argv0: "claude"},
		"/dev/ttys041": {PID: 51606, Name: "node", Argv0: "pi"},
		"/dev/ttys033": {PID: 51805, Name: "btop", Argv0: "btop"},
		"/dev/ttys034": {PID: 51940, Name: "bash", Argv0: "/bin/bash"},
		"/dev/pts/3":   {PID: 7000, Name: "vim", Argv0: "vim"},
		// Gone by the second listing: no argv0.
		"/dev/ttys050": {PID: 7100, Name: "Google Chrome He"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseForegrounds =\n%v\nwant\n%v", got, want)
	}
	// busybox ps has no tpgid: the column holds the tty, so nothing is read.
	if got := parseForegrounds("  1 ttys001 sh\n--herdrex-ps--\n  1 sh\n"); len(got) != 0 {
		t.Errorf("rows without tpgid gave %v", got)
	}
}

// ps lists only the terminals asked for, by the names ps takes, and leaves
// out a name it could not pass to sh as it is.
func TestPSForegroundsCommand(t *testing.T) {
	got := psForegrounds([]string{"/dev/ttys003", "/dev/pts/3", "/dev/tty;rm", "ttys9"})
	want := "ps -ww -t ttys003,pts/3,ttys9 -o pid=,tpgid=,tty=,ucomm= && echo --herdrex-ps-- && ps -ww -t ttys003,pts/3,ttys9 -o pid=,args="
	if got != want {
		t.Fatalf("psForegrounds =\n%s\nwant\n%s", got, want)
	}
	if got := psForegrounds([]string{"/dev/tty;rm"}); got != "" {
		t.Errorf("psForegrounds of no usable terminal = %q, want none", got)
	}
}
