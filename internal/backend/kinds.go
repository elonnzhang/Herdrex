package backend

import "github.com/elonnzhang/herdrex/pkg/rex"

// A Kind is what a block is, as Rex names it: its creator and flavor, the
// kinds of user interface it presents, and what it accepts when items are
// dropped on it.
type Kind struct {
	Creator, Flavor string
	UI, Drop        []string
	// Label is the label a new block of this kind takes, or "" for the
	// backend's own, such as the terminal's title.
	Label string
}

// TerminalUI is what every Herdrex block presents, as ui in session.view
// and block_created: a terminal.
var TerminalUI = []string{"terminal"}

// The kinds of block Herdrex makes, as Rex 1.1.0-preview.4 describes its
// own: a shell takes files, folders and text dropped on it, and a viewer,
// labeled file, takes the same.
var (
	ShellKind = Kind{
		Creator: rex.TerminalCreator, Flavor: rex.ShellFlavor, UI: TerminalUI,
		Drop: []string{"file", "directory", "text/plain"},
	}
	ViewerKind = Kind{
		Creator: rex.ViewerCreator, Flavor: rex.ViewerFlavor, UI: TerminalUI,
		Drop: []string{"file", "directory", "text/plain"}, Label: "file",
	}
)

// KindOf is the kind of a block whose flavor is flavor, the shell's for ""
// or a flavor Herdrex does not make.
func KindOf(flavor string) Kind {
	if flavor == rex.ViewerFlavor {
		return ViewerKind
	}
	return ShellKind
}
