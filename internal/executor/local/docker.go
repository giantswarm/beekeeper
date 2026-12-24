// Package local runs accepted sessions in digest-pinned Linux containers on the runner's machine.
package local

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/giantswarm/beekeeper/internal/executor"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

// Profile is the host's configuration for one advertised harness and subscription.
// Origin serves the provider API. Transport may authenticate as the subscription
// on the host, e.g. through a local authenticated provider gateway.
type Profile struct {
	Harness, Subscription, Provider string
	Model, Origin                   string
	Transport                       http.RoundTripper `json:"-"`
	// Image and Toolchains override the local platform pins when an installation upgrades.
	Image      string
	Toolchains map[string]string
	// CPUs and Memory cap each session container, as Docker's --cpus and
	// --memory. Memory also caps swap, so a session cannot swap past it.
	// Zero or empty leaves the resource uncapped.
	CPUs   float64
	Memory string
}

const (
	codex    = "codex"
	claude   = "claude"
	omp      = "omp"
	netImage = "gsoci.azurecr.io/giantswarm/agent-toolchains/net@sha256:7f058d7f70e228941ed1e562a0c28d14be838aff4200b12de58b09010b08f902"
	localAPI = "http://127.0.0.1:8765"
)

var platformImages = map[string]string{
	codex:  "gsoci.azurecr.io/giantswarm/kagent/codex-harness@sha256:2518029a1d01c761746c07c6269c386aabd5d426512615d128396ebbb85f0bc3",
	claude: "gsoci.azurecr.io/giantswarm/kagent/claude-harness@sha256:51b143b04fad5a6abc68f1fa1bad2ae94da34ccd6d1189130ab89f90e33aa728",
	omp:    "gsoci.azurecr.io/giantswarm/kagent/omp-harness@sha256:a9c66d97b42a48f4b1e6c511fd1b73ec4c25b46958a051863531dd8b3c3e0adc",
}
var (
	pin      = regexp.MustCompile(`^[a-z0-9][a-zA-Z0-9.:/_-]*@sha256:[0-9a-f]{64}$`)
	toolName = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	repoName = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9_.-]+$`)
	memory   = regexp.MustCompile(`^[1-9][0-9]*[bkmgBKMG]?$`)
)

func (p Profile) validate() error {
	origin, err := url.Parse(p.Origin)
	if err != nil {
		return fmt.Errorf("parse model origin: %w", err)
	}
	loopback := origin.Hostname() == "localhost" || origin.Hostname() == "127.0.0.1" || origin.Hostname() == "::1"
	allowedScheme := origin.Scheme == "https" || (origin.Scheme == "http" && loopback)
	if origin.Hostname() == "" || origin.User != nil || origin.RawQuery != "" || origin.Fragment != "" ||
		!allowedScheme {
		return fmt.Errorf("model origin must be HTTPS or loopback HTTP")
	}
	if platformImages[p.Harness] == "" || !pin.MatchString(p.Image) || p.Model == "" || p.Provider == "" || p.Subscription == "" {
		return fmt.Errorf("incomplete or unsupported profile for harness %q", p.Harness)
	}
	for name, image := range p.Toolchains {
		if !toolName.MatchString(name) || !pin.MatchString(image) {
			return fmt.Errorf("invalid toolchain name or image digest for %q", name)
		}
	}
	if p.CPUs < 0 || math.IsNaN(p.CPUs) || math.IsInf(p.CPUs, 0) {
		return fmt.Errorf("profile cpus %v is not a positive number", p.CPUs)
	}
	if p.Memory != "" && !memory.MatchString(p.Memory) {
		return fmt.Errorf("profile memory %q is not a size such as 4g", p.Memory)
	}
	return nil
}

// Only this fixed script is interpreted. All task data is passed in argv or
// read from the prompt file. Git also validates the branch as a literal ref.
const launch = `set -eu
/opt/kagent/tools/net/bin/websocat -b tcp-l:127.0.0.1:8765 unix:/run/session.sock &
/opt/kagent/tools/net/bin/curl -fsS --retry 5 --retry-connrefused http://127.0.0.1:8765/ready >/dev/null
repo=$1 branch=$2
shift 2
if [ -n "$repo" ]; then
    if [ -n "$GIT_NAME" ]; then git config --global user.name "$GIT_NAME"; fi
    if [ -n "$GIT_EMAIL" ]; then git config --global user.email "$GIT_EMAIL"; fi
    url="https://github.com/$repo.git"
    git config --global "url.http://127.0.0.1:8765/git/$repo.git.insteadOf" "$url"
    git clone -- "$url" . >&2
    if [ -n "$branch" ]; then
        git check-ref-format "refs/heads/$branch"
        if git show-ref --verify --quiet "refs/remotes/origin/$branch"; then
            git switch -- "$branch" >&2
        else
            git switch -c "$branch" >&2
        fi
    fi
fi
if [ "$1" = omp ]; then
    mkdir -p "$PI_CODING_AGENT_DIR"
    printf '%s\n' "$OMP_MODELS" > "$PI_CODING_AGENT_DIR/models.yml"
    unset OMP_MODELS
fi
command -v "$1" >/dev/null
echo beekeeper-harness-ready
exec "$@" </run/task
`

func containerArgs(p Profile, offer runnerapi.Offer, access executor.GitAccess, prompt, socket, gitName, gitEmail string) []string {
	args := []string{"create", "--pull=never", "--network=none", "--user=65532:65532", "--read-only",
		"--cap-drop=ALL", "--security-opt=no-new-privileges", "--pids-limit=512", "--log-driver=none",
		"--workdir=/workspace", "--entrypoint=/usr/bin/env",
		"--tmpfs=/workspace:rw,exec,nosuid,nodev,uid=65532,gid=65532,mode=0700",
		"--tmpfs=/home/agent:rw,exec,nosuid,nodev,uid=65532,gid=65532,mode=0700", "--tmpfs=/tmp:rw,nosuid,nodev,mode=1777",
		"--mount", "type=bind,readonly,dst=/run/task,src=" + prompt,
		"--mount", "type=bind,readonly,dst=/run/session.sock,src=" + socket}
	if p.CPUs > 0 {
		args = append(args, "--cpus="+strconv.FormatFloat(p.CPUs, 'f', -1, 64))
	}
	if p.Memory != "" {
		args = append(args, "--memory="+p.Memory, "--memory-swap="+p.Memory)
	}
	path := "/usr/local/bin:/usr/bin:/bin"
	names := make([]string, 0, len(p.Toolchains))
	for name := range p.Toolchains {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		prefix := "/opt/kagent/tools/" + name
		args = append(args, "--mount", "type=image,readonly,src="+p.Toolchains[name]+",dst="+prefix)
		path += ":" + prefix + "/bin"
	}
	args = append(args, p.Image, "-i", "HOME=/home/agent", "PATH="+path, "LANG=C.UTF-8", "GIT_TERMINAL_PROMPT=0", "GIT_NAME="+gitName, "GIT_EMAIL="+gitEmail)
	var command []string
	switch p.Harness {
	case codex:
		command = []string{codex, "exec", "--json", "--ephemeral", "--sandbox", "danger-full-access", "--skip-git-repo-check", "-m", p.Model,
			"-c", `model_provider="session"`, "-c", `model_providers.session={name="session",base_url="http://127.0.0.1:8765/v1",wire_api="responses"}`, "-"}
	case claude:
		args = append(args, "ANTHROPIC_BASE_URL="+localAPI, "ANTHROPIC_API_KEY=session")
		command = []string{claude, "--bare", "-p", "--verbose", "--output-format", "stream-json", "--permission-mode", "bypassPermissions", "--model", p.Model}
	case omp:
		// Use OMP's platform provider schema and keep its entire config in the session home.
		modelID, _ := json.Marshal(p.Model)
		models := fmt.Sprintf(`{"providers":{"session":{"baseUrl":%q,"api":"anthropic-messages","auth":"none","models":[{"id":%s}]}}}`, localAPI, modelID)
		args = append(args, "PI_CODING_AGENT_DIR=/home/agent/.omp/agent", "OMP_MODELS="+models)
		command = []string{omp, "--print", "--mode", "json", "--no-session", "--offline", "--no-extensions", "--no-title", "--approval-mode", "yolo", "--model", "session/" + p.Model}
	}
	repo, branch := offer.Repo, offer.Branch
	if !access.Authenticated() {
		// Without git access the session gets no checkout and no remote at the host.
		repo, branch = "", ""
	}
	args = append(args, "/bin/sh", "-c", launch, "beekeeper", repo, branch)
	return append(args, command...)
}

func validRepo(repo string) bool {
	_, name, _ := strings.Cut(repo, "/")
	return repoName.MatchString(repo) && name != "." && name != ".."
}
