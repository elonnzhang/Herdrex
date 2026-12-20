package backend

import (
	"os/user"
	"sync"
)

// LocalUser is the name of the user herdrex runs as, which process_changed
// names next to the user ID of a process on this machine, or nil when it
// cannot be looked up.
var LocalUser = sync.OnceValue(func() *string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return &u.Username
	}
	return nil
})
