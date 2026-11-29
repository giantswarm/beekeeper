package executor

import "fmt"

// GitAccess is the git power a runner lends its sessions. The zero value
// lends none.
type GitAccess string

const (
	// GitNone gives sessions no git: no checkout, fetch, push or credential.
	GitNone GitAccess = "none"
	// GitRead lends the host's git login for fetching. Sessions cannot push.
	GitRead GitAccess = "read"
	// GitWrite lends the host's git login for fetching and pushing.
	GitWrite GitAccess = "write"
)

// ParseGitAccess reads a configured access level. Empty is GitNone.
func ParseGitAccess(s string) (GitAccess, error) {
	switch a := GitAccess(s); a {
	case "":
		return GitNone, nil
	case GitNone, GitRead, GitWrite:
		return a, nil
	}
	return "", fmt.Errorf("%q is not one of none, read, write", s)
}

// Authenticated reports whether sessions reach git repositories, as the host.
func (a GitAccess) Authenticated() bool { return a == GitRead || a == GitWrite }

// CanPush reports whether sessions may push.
func (a GitAccess) CanPush() bool { return a == GitWrite }
