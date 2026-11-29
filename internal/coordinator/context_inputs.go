package coordinator

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	contextPrefix = "bk1."
	maxContextRef = 4096
	repoPath      = `[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+`
	githubPath    = `https://github\.com/(` + repoPath + `)/`
	shaPattern    = `[a-fA-F0-9]{7,40}`

	// ContextRepoPattern, ContextIssuePattern and ContextCulpritPattern describe
	// the repository and GitHub references accepted by the tool's input schema.
	ContextRepoPattern    = "^" + repoPath + "$"
	ContextIssuePattern   = "^(?:" + githubPath + `issues/[1-9][0-9]*)?$`
	ContextCulpritPattern = `^(?:` + shaPattern + "|" + githubPath + `(?:commit/` + shaPattern + `|pull/[1-9][0-9]*))?$`
)

var (
	repoRE    = regexp.MustCompile(ContextRepoPattern)
	issueRE   = regexp.MustCompile(ContextIssuePattern)
	culpritRE = regexp.MustCompile(ContextCulpritPattern)
	prDigits  = regexp.MustCompile(`^0*[1-9][0-9]*$`)
)

// Field order is the lexicographic key order of the reference payload.
type contextInputs struct {
	Branch  string      `json:"branch,omitempty"`
	Culprit string      `json:"culprit,omitempty"`
	Issue   string      `json:"issue,omitempty"`
	PR      json.Number `json:"pr,omitempty"`
	Repo    string      `json:"repo"`
	Verdict any         `json:"verdict,omitempty"`
}

func validRepoPath(repo string) bool {
	_, name, _ := strings.Cut(repo, "/")
	return repoRE.MatchString(repo) && name != "." && name != ".."
}

func validGitHubRef(value string, re *regexp.Regexp) bool {
	m := re.FindStringSubmatch(value)
	// A bare culprit SHA has no repository capture.
	return m != nil && (m[1] == "" || validRepoPath(m[1]))
}

// Check git's refname rules for a shorthand branch without invoking git.
func validBranch(branch string) bool {
	if branch == "@" || branch == "HEAD" || strings.HasPrefix(branch, "-") || strings.HasSuffix(branch, ".") ||
		strings.Contains(branch, "..") || strings.Contains(branch, "@{") || strings.ContainsAny(branch, " ~^:?*[\\") ||
		strings.ContainsFunc(branch, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return false
	}
	for part := range strings.SplitSeq(branch, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

func contextPR(raw json.RawMessage) (json.Number, error) {
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil && prDigits.MatchString(s) {
			return json.Number(strings.TrimLeft(s, "0")), nil
		}
	} else if n, ok := new(big.Rat).SetString(string(raw)); ok && n.IsInt() && n.Sign() > 0 {
		// Avoid expanding a large exponent that cannot fit in a reference.
		if n.Num().BitLen() > 4*maxContextRef {
			return "", fmt.Errorf("%w: context inputs too large", ErrInvalid)
		}
		return json.Number(n.Num().String()), nil
	}
	return "", fmt.Errorf("%w: pr must be a positive integer or decimal string", ErrInvalid)
}

func parseContextInputs(args map[string]json.RawMessage) (contextInputs, error) {
	var in contextInputs
	text := map[string]*string{"repo": &in.Repo, "issue": &in.Issue, "branch": &in.Branch, "culprit": &in.Culprit}
	for name, raw := range args {
		if dst, ok := text[name]; ok {
			// JSON null leaves the zero string in place.
			if err := json.Unmarshal(raw, dst); err != nil {
				return in, fmt.Errorf("%w: %s must be a string", ErrInvalid, name)
			}
			continue
		}
		if name != "pr" && name != "verdict" {
			return in, fmt.Errorf("%w: unknown context argument %q", ErrInvalid, name)
		}
		raw = bytes.TrimSpace(raw)
		if bytes.Equal(raw, []byte("null")) || bytes.Equal(raw, []byte(`""`)) {
			continue
		}
		if !json.Valid(raw) {
			return in, fmt.Errorf("%w: %s must be JSON", ErrInvalid, name)
		}
		if name == "pr" {
			n, err := contextPR(raw)
			if err != nil {
				return in, err
			}
			in.PR = n
		} else {
			d := json.NewDecoder(bytes.NewReader(raw))
			d.UseNumber() // Preserve large integers, including inside arrays and objects.
			if err := d.Decode(&in.Verdict); err != nil {
				return in, fmt.Errorf("%w: verdict: %w", ErrInvalid, err)
			}
		}
	}
	switch {
	case !validRepoPath(in.Repo):
		return in, fmt.Errorf("%w: repo must be owner/name", ErrInvalid)
	case in.Issue != "" && !validGitHubRef(in.Issue, issueRE):
		return in, fmt.Errorf("%w: issue must be a GitHub issue URL", ErrInvalid)
	case in.Branch != "" && !validBranch(in.Branch):
		return in, fmt.Errorf("%w: branch must be a git branch name", ErrInvalid)
	case in.Culprit != "" && !validGitHubRef(in.Culprit, culpritRE):
		return in, fmt.Errorf("%w: culprit must be a commit SHA or GitHub commit or pull request URL", ErrInvalid)
	}
	return in, nil
}

func (in contextInputs) reference() (string, error) {
	data, err := json.Marshal(in)
	if err != nil {
		return "", err
	}
	if len(contextPrefix)+base64.RawURLEncoding.EncodedLen(len(data)) > maxContextRef {
		return "", fmt.Errorf("%w: context inputs too large", ErrInvalid)
	}
	return contextPrefix + base64.RawURLEncoding.EncodeToString(data), nil
}

func decodeContextRef(ref string) (contextInputs, error) {
	if len(ref) > maxContextRef {
		return contextInputs{}, fmt.Errorf("%w: context inputs too large", ErrInvalid)
	}
	data, err := base64.RawURLEncoding.Strict().DecodeString(strings.TrimPrefix(ref, contextPrefix))
	var args map[string]json.RawMessage
	if err != nil || !utf8.Valid(data) || json.Unmarshal(data, &args) != nil {
		return contextInputs{}, fmt.Errorf("%w: malformed context reference", ErrInvalid)
	}
	in, err := parseContextInputs(args)
	if err != nil {
		return in, err
	}
	canonical, err := in.reference()
	if err != nil {
		return in, err
	}
	if ref != canonical {
		return in, fmt.Errorf("%w: context reference is not canonical", ErrInvalid)
	}
	return in, nil
}
