// Package backend provides Herdrex's shared stateful host kit (Common,
// Model/Tracker, IDs, Files, Targets) on top of the Rex SDK in pkg/rex/api
// and pkg/rex/server.
//
// Each backend implementation (Herdr, hc, tmux) embeds Common (which embeds
// server.Unsupported) and implements server.Backend. Register binds Common and
// delegates method dispatch to pkg/rex/server.
//
//	backend impl -> internal/backend -> pkg/rex/server & pkg/rex/api -> Rex
//
// To follow a newer Rex release, run tools/apidoc/update-rex.sh with its rex
// binary to regenerate pkg/rex/{api,client,server} and internal/backend aliases.
package backend

import (
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// Schema version constants re-exported from pkg/rex/api.
const (
	RexVersion     = api.RexVersion
	RexCommit      = api.RexCommit
	APIRevision    = api.APIRevision
	APIMinRevision = api.APIMinRevision
	SchemaSHA256   = api.SchemaSHA256
)

// Methods lists every Rex call and the Go method that serves it.
var Methods = api.Methods

// Core server interfaces and types re-exported from pkg/rex/server and pkg/rex/api.
type (
	Backend     = server.Backend
	Data        = server.Data
	Hooks       = server.Hooks
	Unsupported = server.Unsupported
	BlockTarget = api.BlockTarget
	Method      = api.Method
)

func notSupported(method string) error {
	return rex.NewError(rex.CodeNotSupported, method+" is not supported by this backend", 501)
}

func badRequest(msg string) error {
	return rex.NewError(rex.CodeBadRequest, msg, 400)
}
