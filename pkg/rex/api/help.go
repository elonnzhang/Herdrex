package api

import _ "embed"

// HelpJSON is the Rex server API document the generated code follows, served as
// help.all and session.help.
//
//go:embed rex-help.json
var HelpJSON []byte

// TerminalCreatorJSON is the terminal block creator description and its block
// event schemas.
//
//go:embed terminal_creator.json
var TerminalCreatorJSON []byte

// ViewerCreatorJSON is the viewer's block_creator.list entry, and
// ViewerBlockAPIJSON the api that session.describe_block gives for a viewer
// block, as Rex 1.1.0-preview.2 answered them: host_id left out, and only
// the events Herdrex sends, as for the terminal (no progress_report or
// url_clicked).
//
//go:embed viewer_creator.json
var ViewerCreatorJSON []byte

//go:embed viewer_block_api.json
var ViewerBlockAPIJSON []byte
