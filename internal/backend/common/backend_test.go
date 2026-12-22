package common

import (
	"context"
	"errors"
	"testing"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

var (
	_ server.Backend = server.Unsupported{}
	_ server.Backend = (*Common)(nil)
	_ server.Backend = (*fakeImpl)(nil)
)

type fakeImpl struct {
	Common
}

func (*fakeImpl) ServerStatus(context.Context, *server.Client) (*api.ServerStatusResult, error) {
	return &api.ServerStatusResult{PID: 42}, nil
}

func TestEmbedding(t *testing.T) {
	var b server.Backend = &fakeImpl{Common: Common{Version: "herdrex/test"}}
	ctx := t.Context()

	st, err := b.ServerStatus(ctx, nil)
	if err != nil || st.PID != 42 {
		t.Errorf("ServerStatus = %+v, %v; want the implementation's override", st, err)
	}
	v, err := b.ServerVersion(ctx, nil)
	if err != nil || v.RexVersion != "herdrex/test" {
		t.Errorf("ServerVersion = %+v, %v; want Common's", v, err)
	}
	_, err = b.SessionNewSplit(ctx, nil, &api.SessionNewSplitParams{})
	if code := rexCode(err); code != rex.CodeNotSupported {
		t.Errorf("SessionNewSplit error code = %q; want server.Unsupported's %q", code, rex.CodeNotSupported)
	}
	if _, err := b.ClientUndoClose(ctx, nil); rexCode(err) != rex.CodeNotFound {
		t.Errorf("ClientUndoClose error = %v; want not_found", err)
	}
}

func rexCode(err error) string {
	var e *rex.Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}
