package backend

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

var (
	_ Backend = Unsupported{}
	_ Backend = (*Common)(nil)
	_ Backend = (*fakeImpl)(nil)
)

type fakeImpl struct {
	Common
}

func (*fakeImpl) ServerStatus(context.Context, *server.Client) (*ServerStatusResult, error) {
	return &ServerStatusResult{PID: 42}, nil
}

func TestMethodsMatchBackend(t *testing.T) {
	iface := reflect.TypeFor[Backend]()
	served := map[string]bool{}
	seen := map[string]bool{}
	for _, m := range Methods {
		if seen[m.Rex] {
			t.Errorf("%s is listed twice", m.Rex)
		}
		seen[m.Rex] = true
		if m.ServedBy != "" {
			if m.Go != "" || m.Interface != "" {
				t.Errorf("%s is served by %s but names %s.%s", m.Rex, m.ServedBy, m.Interface, m.Go)
			}
			continue
		}
		if _, ok := iface.MethodByName(m.Go); !ok {
			t.Errorf("%s: Backend has no method %s", m.Rex, m.Go)
		}
		served[m.Go] = true
	}
	extra := map[string]bool{"DataSource": true, "ClientGone": true, "ClientDetached": true}
	for i := range iface.NumMethod() {
		name := iface.Method(i).Name
		if !served[name] && !extra[name] {
			t.Errorf("Backend method %s serves no Rex call", name)
		}
	}
}

func TestFollowsRexVersion(t *testing.T) {
	if APIRevision != rex.APIRevision || APIMinRevision != rex.APIMinRevision {
		t.Errorf("backend follows API revisions %d..%d, pkg/rex serves %d..%d; regenerate with tools/apidoc/gogen.py",
			APIMinRevision, APIRevision, rex.APIMinRevision, rex.APIRevision)
	}
	if sum := fmt.Sprintf("%x", sha256.Sum256(help)); sum != SchemaSHA256 {
		t.Errorf("rex-help.json changed (sha256 %s, generated from %s); regenerate with tools/apidoc/gogen.py", sum, SchemaSHA256)
	}
	for _, m := range Methods {
		if m.Since != 0 && (m.Since <= APIMinRevision || m.Since > APIRevision) {
			t.Errorf("%s since revision %d is outside %d..%d", m.Rex, m.Since, APIMinRevision, APIRevision)
		}
	}
}

func TestEmbedding(t *testing.T) {
	var b Backend = &fakeImpl{Common: Common{Version: "herdrex/test"}}
	ctx := t.Context()

	st, err := b.ServerStatus(ctx, nil)
	if err != nil || st.PID != 42 {
		t.Errorf("ServerStatus = %+v, %v; want the implementation's override", st, err)
	}
	v, err := b.ServerVersion(ctx, nil)
	if err != nil || v.RexVersion != "herdrex/test" {
		t.Errorf("ServerVersion = %+v, %v; want Common's", v, err)
	}
	_, err = b.SessionNewSplit(ctx, nil, &SessionNewSplitParams{})
	if code := rexCode(err); code != rex.CodeNotSupported {
		t.Errorf("SessionNewSplit error code = %q; want Unsupported's %q", code, rex.CodeNotSupported)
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
