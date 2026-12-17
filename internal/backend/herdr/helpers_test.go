package herdr

import (
	"github.com/elonnzhang/herdrex/internal/backend"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

// registered is New, registered on a server of its own.
func registered(socket string) *Backend {
	b := New(socket)
	if err := backend.Register(rexsvr.New(), b); err != nil {
		panic(err)
	}
	return b
}
