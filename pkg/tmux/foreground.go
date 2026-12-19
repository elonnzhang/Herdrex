package tmux

import (
	"context"
	"strconv"
	"strings"
)

// Foreground is the process group leader in the foreground of a terminal:
// the program a pane runs at the moment, which tmux's pane_current_command
// names only by its process name. Name is the process name, as Rex reports
// it (Claude Code's is its version); Argv0 is its argv[0].
type Foreground struct {
	PID   int
	Name  string
	Argv0 string
}

// psForegrounds is the sh command that lists, for the processes of the
// terminals (device paths, such as a pane's pane_tty), each one's pid, the
// foreground process group of its terminal (tpgid), its terminal and its
// name, then, after a line of its own, each pid and its arguments. The name
// and the arguments may hold spaces, so each comes last on its line. It
// leaves out a terminal whose name is not plain, and is "" when none is.
// Listing the terminals alone, not every process, keeps ps cheap: about 12
// ms for 8 terminals on macOS, against 80 ms for 750 processes.
func psForegrounds(ttys []string) string {
	var names []string
	for _, t := range ttys {
		n := strings.TrimPrefix(t, "/dev/")
		if n != "" && !strings.ContainsFunc(n, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-", r))
		}) {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return ""
	}
	list := strings.Join(names, ",")
	return "ps -ww -t " + list + " -o pid=,tpgid=,tty=,ucomm= && echo " + psSplit + " && ps -ww -t " + list + " -o pid=,args="
}

const psSplit = "--herdrex-ps--"

// Foregrounds reads with ps the foreground process of each of the
// terminals, where tmux runs, here or through Target.Via, keyed by terminal
// device path. It reports an error when ps fails, and nothing for a ps
// without the tpgid column, such as busybox's, or no terminals.
func (d *CLIDriver) Foregrounds(ctx context.Context, ttys []string) (map[string]Foreground, error) {
	cmd := psForegrounds(ttys)
	if cmd == "" {
		return map[string]Foreground{}, nil
	}
	out, err := d.Target.exec(ctx, "sh", "-c", cmd).Output()
	if err != nil {
		return nil, err
	}
	return parseForegrounds(string(out)), nil
}

// parseForegrounds reads psForegrounds' output and keeps each terminal's
// foreground process group leader, the process whose pid is its terminal's
// tpgid.
func parseForegrounds(out string) map[string]Foreground {
	names, args, _ := strings.Cut(out, psSplit+"\n")
	argv0 := map[int]string{}
	for line := range strings.SplitSeq(args, "\n") {
		pid, rest, ok := cutField(line)
		if n, err := strconv.Atoi(pid); ok && err == nil {
			if f := strings.Fields(rest); len(f) > 0 {
				argv0[n] = f[0]
			}
		}
	}
	fgs := map[string]Foreground{}
	for line := range strings.SplitSeq(names, "\n") {
		pidS, rest, ok1 := cutField(line)
		tpgidS, rest, ok2 := cutField(rest)
		tty, name, ok3 := cutField(rest)
		pid, err1 := strconv.Atoi(pidS)
		tpgid, err2 := strconv.Atoi(tpgidS)
		if !ok1 || !ok2 || !ok3 || err1 != nil || err2 != nil || pid <= 0 || pid != tpgid || name == "" {
			continue
		}
		if tty == "?" || tty == "??" || tty == "-" {
			continue
		}
		fgs["/dev/"+tty] = Foreground{PID: pid, Name: name, Argv0: argv0[pid]}
	}
	return fgs
}

// cutField splits off the first blank-separated field of s and returns the
// rest with its leading blanks and trailing space removed.
func cutField(s string) (field, rest string, ok bool) {
	s = strings.TrimLeft(s, " \t")
	i := strings.IndexAny(s, " \t")
	if i < 0 {
		return s, "", s != ""
	}
	return s[:i], strings.TrimSpace(s[i:]), true
}
