//go:build darwin || linux

package viewer

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// TTY is the process's controlling terminal, in raw mode until Restore.
type TTY struct {
	in, out *os.File
	saved   *unix.Termios
	resized <-chan os.Signal
}

// OpenTTY puts stdin into raw mode and returns it with stdout as a Term.
func OpenTTY() (*TTY, error) {
	fd := int(os.Stdin.Fd())
	saved, err := unix.IoctlGetTermios(fd, ioctlGetTermios)
	if err != nil {
		return nil, err
	}
	raw := *saved
	raw.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	raw.Oflag &^= unix.OPOST
	raw.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	raw.Cflag &^= unix.CSIZE | unix.PARENB
	raw.Cflag |= unix.CS8
	raw.Cc[unix.VMIN] = 1
	raw.Cc[unix.VTIME] = 0
	if err := unix.IoctlSetTermios(fd, ioctlSetTermios, &raw); err != nil {
		return nil, err
	}
	return &TTY{in: os.Stdin, out: os.Stdout, saved: saved, resized: signalResized(syscall.SIGWINCH)}, nil
}

func (t *TTY) Read(p []byte) (int, error)  { return t.in.Read(p) }
func (t *TTY) Write(p []byte) (int, error) { return t.out.Write(p) }

// Size is the terminal's columns and rows.
func (t *TTY) Size() (int, int, error) {
	ws, err := unix.IoctlGetWinsize(int(t.out.Fd()), unix.TIOCGWINSZ)
	if err != nil {
		return 0, 0, err
	}
	return int(ws.Col), int(ws.Row), nil
}

// Resized delivers a value on each SIGWINCH.
func (t *TTY) Resized() <-chan os.Signal { return t.resized }

// Restore puts the terminal back as OpenTTY found it.
func (t *TTY) Restore() {
	unix.IoctlSetTermios(int(t.in.Fd()), ioctlSetTermios, t.saved)
}
