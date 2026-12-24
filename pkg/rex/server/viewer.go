package server

import (
	"context"
	"strings"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
)

// BlockCreators is implemented by a Backend whose blocks are not all
// terminals. BlockCreator names the creator of block t, such as
// rex.ViewerCreator, or fails as a call on a block that does not exist
// would. block.method then serves only that creator's methods. A Backend
// without it serves terminal blocks only.
type BlockCreators interface {
	BlockCreator(ctx context.Context, c *Client, t api.BlockTarget) (string, error)
}

// viewerTerminalMethods are the terminal methods a viewer block also
// answers, as Rex 1.1.0-preview.2's session.describe_block listed them for
// one. The terminal's other methods, such as ports and upload_begin, are
// method_not_found on a viewer.
var viewerTerminalMethods = map[string]bool{
	"blob_read": true, "clear": true, "clipboard_read": true, "format": true,
	"input": true, "modes": true, "process": true, "program_status": true,
	"pwd": true, "reset": true, "resize": true, "set_theme": true,
	"size": true, "title": true, "write": true,
}

// ViewerTerminalMethods reports whether a viewer block answers the terminal
// method name.
func ViewerTerminalMethods(name string) bool { return viewerTerminalMethods[name] }

// blockTable is every block method a Backend serves, by creator and then by
// method name without the creator's prefix.
type blockTable map[string]map[string]blockHandler

// find returns the handler of method on a block of creator, or nil. method
// may carry creator's prefix, but not another creator's.
func (bt blockTable) find(creator, method string) blockHandler {
	name := strings.TrimPrefix(method, creator+".")
	if creator == rex.ViewerCreator {
		if h := bt[rex.ViewerCreator][name]; h != nil {
			return h
		}
		if viewerTerminalMethods[name] {
			return bt[rex.TerminalCreator][name]
		}
		return nil
	}
	return bt[creator][name]
}

// blocksOf is every block method b serves: the terminal's, and the
// viewer's when b names its blocks' creators.
func blocksOf(b Backend) blockTable {
	bt := blockTable{rex.TerminalCreator: {}}
	for name, h := range blockMethods {
		bt[rex.TerminalCreator][name] = h(b)
	}
	if _, ok := b.(BlockCreators); ok {
		bt[rex.ViewerCreator] = map[string]blockHandler{}
		for name, h := range viewerMethods {
			bt[rex.ViewerCreator][name] = h(b)
		}
	}
	return bt
}

// creatorOf is the creator of block t on b: terminal unless b names it.
func creatorOf(ctx context.Context, b Backend, c *Client, t api.BlockTarget) (string, error) {
	if bc, ok := b.(BlockCreators); ok {
		return bc.BlockCreator(ctx, c, t)
	}
	return rex.TerminalCreator, nil
}
