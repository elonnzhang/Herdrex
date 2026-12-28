// Package backend provides Herdrex's shared Rex Model/Tracker engine and
// topology helpers, re-exporting Common and Register from internal/backend/common
// and API/server contracts from pkg/rex/api and pkg/rex/server.
//
//	backend impl -> internal/backend -> internal/backend/common -> pkg/rex/{api,server}
package backend

import (
	"github.com/elonnzhang/herdrex/internal/backend/common"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// Schema version constants re-exported from pkg/rex/api.
const (
	RexVersion     = api.RexVersion
	APIRevision    = api.APIRevision
	APIMinRevision = api.APIMinRevision
)

// Methods lists every Rex call and the Go method that serves it.
var Methods = api.Methods

// Core server interfaces and Common host types re-exported from pkg/rex and
// internal/backend/common.
type (
	Backend     = server.Backend
	Data        = server.Data
	Unsupported = server.Unsupported
	BlockTarget = api.BlockTarget

	Common        = common.Common
	Size          = common.Size
	Sizer         = common.Sizer
	OwnerWatcher  = common.OwnerWatcher
	FocusPlacer   = common.FocusPlacer
	Files         = common.Files
	FileSource    = common.FileSource
	UploadLimit   = common.UploadLimit
	ListDirResult = common.ListDirResult
	FileMeta      = common.FileMeta
	LocalFiles    = common.LocalFiles
)

// Register serves b on srv, binding Common and attaching its focus/session
// tracking middleware.
func Register(srv *server.Server, b Backend) error {
	return common.Register(srv, b)
}

// TerminalCreator returns the terminal block_creator.list entry for hostID.
func TerminalCreator(hostID string) Creator {
	return common.TerminalCreator(hostID)
}

// ViewerCreator returns the viewer block_creator.list entry for hostID.
func ViewerCreator(hostID string) Creator {
	return common.ViewerCreator(hostID)
}

// ViewerBlockAPI is the api session.describe_block gives for a viewer.
func ViewerBlockAPI() API {
	return common.ViewerBlockAPI()
}

// APIForRevision returns a as a connection that agreed on rev sees it.
func APIForRevision(a API, rev int) API {
	return common.APIForRevision(a, rev)
}

// CreatorForRevision returns cr as a connection that agreed on rev sees it.
func CreatorForRevision(cr Creator, rev int) Creator {
	return common.CreatorForRevision(cr, rev)
}

func badRequest(msg string) error {
	return rex.NewError(rex.CodeBadRequest, msg, 400)
}
