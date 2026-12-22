// Package common provides a reusable stateful Rex Backend base (Common) on top
// of pkg/rex/api and pkg/rex/server: block ownership and size arbitration,
// focus history, client keymaps/actions/perform, file listing/upload/download,
// blob paging, and OSC 52 clipboard storage.
package common

import (
	"encoding/json"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
)

func badRequest(msg string) error {
	return rex.NewError(rex.CodeBadRequest, msg, 400)
}

func notSupported(method string) error {
	return rex.NewError(rex.CodeNotSupported, method+" is not supported by this backend", 501)
}

func convert(in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// SizeChangedOf is the size_changed payload for size s. As in Rex, a size a
// client asked for has an empty owner object, even for a block nobody owns,
// and any other size a null one.
func SizeChangedOf(s Size, asked bool) api.SizeChanged {
	p := api.SizeChanged{
		Columns:      int64(s.Cols),
		Rows:         int64(s.Rows),
		CellWidthPx:  int64(s.CellWidthPx),
		CellHeightPx: int64(s.CellHeightPx),
	}
	if asked {
		p.Owner = json.RawMessage("{}")
	}
	return p
}
