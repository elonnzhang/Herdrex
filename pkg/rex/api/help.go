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
