//go:build unix

package login

import (
	"os"

	"golang.org/x/sys/unix"
)

// lockFile takes an exclusive lock on f, waiting for it. Closing f
// releases it, as does the end of the process.
func lockFile(f *os.File) error {
	return unix.Flock(int(f.Fd()), unix.LOCK_EX) // #nosec G115 -- a file descriptor fits an int.
}
