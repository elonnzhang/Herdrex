package main

import (
	"log"
	"os"
	"strings"
	"sync"
)

// colorOK reports whether stderr, where the log goes, shows colors: a
// terminal that is not dumb, with NO_COLOR (no-color.org) unset. It is a
// variable so tests can turn colors off.
var colorOK = sync.OnceValue(func() bool {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	info, err := os.Stderr.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
})

// paint wraps s in the SGR attributes sgr, when stderr shows colors.
func paint(sgr, s string) string {
	if s == "" || !colorOK() {
		return s
	}
	return "\x1b[" + sgr + "m" + s + "\x1b[0m"
}

// styleURL is how the log shows an address to connect to.
func styleURL(s string) string { return paint("1;36", s) }

// styleCmd is how the log shows a command or name to type.
func styleCmd(s string) string { return paint("1", s) }

// styleNote is how the log shows detail under a line.
func styleNote(s string) string { return paint("2", s) }

// styleWarn is how the log shows who else may use the bridge.
func styleWarn(s string) string { return paint("33", s) }

// logIndented logs first and, each on a line of its own under it, more,
// lined up with first after the log's timestamp.
func logIndented(first string, more ...string) {
	indent := "\n" + strings.Repeat(" ", logHeaderWidth())
	for _, m := range more {
		first += indent + m
	}
	log.Print(first)
}

// logHeaderWidth is how wide what the log writes before a message is.
func logHeaderWidth() int {
	f := log.Flags()
	w := len(log.Prefix())
	if f&log.Ldate != 0 {
		w += len("2006/01/02 ")
	}
	if f&(log.Ltime|log.Lmicroseconds) != 0 {
		w += len("15:04:05 ")
		if f&log.Lmicroseconds != 0 {
			w += len(".000000")
		}
	}
	return w
}
