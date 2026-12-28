package common

import "github.com/elonnzhang/herdrex/pkg/rex/api"

// KeysRevision is the API revision that added keys and the action metadata
// to block creators, their methods and client actions, as Rex
// 1.1.0-preview.4 did.
const KeysRevision = 69

// APIForRevision returns a as a connection that agreed on rev sees it:
// before KeysRevision there is no keys list and no action object on methods.
func APIForRevision(a api.API, rev int) api.API {
	if rev >= KeysRevision {
		return a
	}
	out := a
	out.Keys = nil
	if len(a.Methods) > 0 {
		methods := make(map[string]api.MethodsEntry, len(a.Methods))
		for name, m := range a.Methods {
			m.Action = nil
			methods[name] = m
		}
		out.Methods = methods
	}
	return out
}

// CreatorForRevision returns cr as a connection that agreed on rev sees it.
func CreatorForRevision(cr api.Creator, rev int) api.Creator {
	cr.API = APIForRevision(cr.API, rev)
	return cr
}

// CreatorsForRevision returns creators as a connection that agreed on rev
// sees them.
func CreatorsForRevision(creators []api.Creator, rev int) []api.Creator {
	if rev >= KeysRevision {
		return creators
	}
	out := make([]api.Creator, len(creators))
	for i, cr := range creators {
		out[i] = CreatorForRevision(cr, rev)
	}
	return out
}
