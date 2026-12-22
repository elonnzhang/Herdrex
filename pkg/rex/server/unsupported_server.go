package server

import (
	"context"

	"github.com/elonnzhang/herdrex/pkg/rex"
)

// Unsupported answers every Rex call with not_supported, ignores the hooks,
// and serves no data streams. Embed it in a Backend implementation so only
// supported methods need to be implemented.
type Unsupported struct{}

func (Unsupported) DataSource(context.Context, *Client, DataRequest) (func(context.Context, *DataStream), error) {
	return nil, notSupported("data.connect")
}

func (Unsupported) ClientGone(*Client)             {}
func (Unsupported) ClientDetached(*Client, string) {}

func notSupported(method string) error {
	return rex.NewError(rex.CodeNotSupported, method+" is not supported by this backend", 501)
}
