// Package plugin holds the herdrex plugin for Rex, a Lua file that
// `herdrex rex install` writes into Rex's config (init.lua here).
package plugin

import _ "embed"

// Rex is the plugin's Lua source.
//
//go:embed init.lua
var Rex []byte
