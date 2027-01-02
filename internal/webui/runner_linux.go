package webui

import (
	"sync"

	"golang.org/x/sys/unix"
)

func init() {
	// In containers PID 1 may never reap orphans. Adopt them so the
	// supervisor can wait for the descendants of its own process group.
	adoptDescendants = sync.OnceValue(func() error {
		return unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0)
	})
}
