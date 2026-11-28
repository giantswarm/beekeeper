package placement

import (
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
)

const (
	offerT1      = "offer t to r1 on claude/claude-1"
	offerT2      = "offer t to r2 on claude/claude-1"
	offerT1Codex = "offer t to r1 on codex/openai-1"
)

type placeCase struct {
	name     string
	tasks    []v1alpha1.AgentTask
	runners  []v1alpha1.Runner
	sessions []v1alpha1.AgentSession
	subs     []v1alpha1.Subscription
	want     []string
}

func (c placeCase) run(t *testing.T) {
	t.Helper()
	subs := c.subs
	if subs == nil {
		subs = []v1alpha1.Subscription{subscription(claude1, anthropic, 10, 10)}
	}
	got := render(Place(Input{Now: now, Tasks: c.tasks, Runners: c.runners, Sessions: c.sessions, Subscriptions: subs}, DefaultPolicy))
	if !slices.Equal(got, c.want) {
		t.Errorf("Place() decided\n  %q\nwant\n  %q", got, c.want)
	}
}

func runCases(t *testing.T, cases []placeCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, c.run)
	}
}

func TestOrder(t *testing.T) {
	runCases(t, []placeCase{
		{
			name: "incidents, then repairs, then continuing, then starting work",
			tasks: []v1alpha1.AgentTask{
				task("start", queuedAgo(time.Hour)),
				task("cont", class(v1alpha1.ClassContinuing), queuedAgo(50*time.Minute)),
				task("repair", class(v1alpha1.ClassRepair), queuedAgo(40*time.Minute)),
				task("incident", class(v1alpha1.ClassIncident)),
			},
			runners: []v1alpha1.Runner{runner("r1", slots(4))},
			want: []string{
				"offer incident to r1 on claude/claude-1",
				"offer repair to r1 on claude/claude-1",
				"offer cont to r1 on claude/claude-1",
				"offer start to r1 on claude/claude-1",
			},
		},
		{
			name: "the first in order takes the last slot",
			tasks: []v1alpha1.AgentTask{
				task("start", queuedAgo(time.Hour)),
				task("incident", class(v1alpha1.ClassIncident)),
			},
			runners: []v1alpha1.Runner{runner("r1")},
			want: []string{
				"offer incident to r1 on claude/claude-1",
				"hold start [slot] no runner has a free slot: r1 1/1",
			},
		},
		{
			name: "within a class, lower priority first",
			tasks: []v1alpha1.AgentTask{
				task("p2", priority(2), queuedAgo(time.Hour)),
				task("p1", priority(1)),
			},
			runners: []v1alpha1.Runner{runner("r1")},
			want: []string{
				"offer p1 to r1 on claude/claude-1",
				"hold p2 [slot] no runner has a free slot: r1 1/1",
			},
		},
		{
			name: "an unset priority goes after every set one",
			tasks: []v1alpha1.AgentTask{
				task("unset", queuedAgo(time.Hour)),
				task("p9", priority(9)),
			},
			runners: []v1alpha1.Runner{runner("r1")},
			want: []string{
				"offer p9 to r1 on claude/claude-1",
				"hold unset [slot] no runner has a free slot: r1 1/1",
			},
		},
		{
			name: "within a class and priority, older first",
			tasks: []v1alpha1.AgentTask{
				task("young", priority(1), queuedAgo(time.Minute)),
				task("old", priority(1), queuedAgo(time.Hour)),
			},
			runners: []v1alpha1.Runner{runner("r1")},
			want: []string{
				"offer old to r1 on claude/claude-1",
				"hold young [slot] no runner has a free slot: r1 1/1",
			},
		},
		{
			name: "ties go by name",
			tasks: []v1alpha1.AgentTask{
				task("b"),
				task("a"),
			},
			runners: []v1alpha1.Runner{runner("r1")},
			want: []string{
				"offer a to r1 on claude/claude-1",
				"hold b [slot] no runner has a free slot: r1 1/1",
			},
		},
		{
			name: "only queued tasks are placed",
			tasks: []v1alpha1.AgentTask{
				task("running", phase(v1alpha1.TaskRunning, "r1")),
				task("done", phase(v1alpha1.TaskSucceeded, "r1")),
				task("new", phase("", "")),
			},
			runners: []v1alpha1.Runner{runner("r1", slots(2))},
			want:    []string{"offer new to r1 on claude/claude-1"},
		},
		{
			name:    "a task past its deadline expires",
			tasks:   []v1alpha1.AgentTask{task("late", deadline(-time.Second)), task("early", deadline(time.Hour))},
			runners: []v1alpha1.Runner{runner("r1")},
			want: []string{
				"offer early to r1 on claude/claude-1",
				"expire late: not started by its deadline 2026-11-26T11:59:59Z",
			},
		},
	})
}

func TestMatching(t *testing.T) {
	runCases(t, []placeCase{
		{
			name:  "no runner registered",
			tasks: []v1alpha1.AgentTask{task("t")},
			want:  []string{"hold t [no_runner] no runner is registered"},
		},
		{
			name:    "the one runner is offline",
			tasks:   []v1alpha1.AgentTask{task("t")},
			runners: []v1alpha1.Runner{runner("r1", offline())},
			want:    []string{"hold t [offline] runner r1 is not connected"},
		},
		{
			name:    "every runner is offline",
			tasks:   []v1alpha1.AgentTask{task("t")},
			runners: []v1alpha1.Runner{runner("r1", offline()), runner("r2", offline())},
			want:    []string{"hold t [offline] no runner is connected"},
		},
		{
			name:    "a runner whose host lost access gets no offer",
			tasks:   []v1alpha1.AgentTask{task("t")},
			runners: []v1alpha1.Runner{runner("r1", hostRefused("host's login expired")), runner("r2", offline())},
			want:    []string{"hold t [host] no runner's host may take work: r1: host's login expired"},
		},
		{
			name:    "a runner whose host was allowed gets the offer",
			tasks:   []v1alpha1.AgentTask{task("t")},
			runners: []v1alpha1.Runner{runner("r1", hostAllowed())},
			want:    []string{offerT1},
		},
		{
			name:    "purposes that don't take the kind",
			tasks:   []v1alpha1.AgentTask{task("t")},
			runners: []v1alpha1.Runner{runner("r1", purposes("review"))},
			want:    []string{"hold t [purpose] no runner takes starting implement tasks"},
		},
		{
			name:    "purposes that take the kind",
			tasks:   []v1alpha1.AgentTask{task("t", kind("review"))},
			runners: []v1alpha1.Runner{runner("r1", purposes("review", "test"))},
			want:    []string{offerT1},
		},
		{
			name:    "a responder takes no other class",
			tasks:   []v1alpha1.AgentTask{task("t", class(v1alpha1.ClassRepair))},
			runners: []v1alpha1.Runner{runner("r1", responder())},
			want:    []string{"hold t [purpose] no runner takes repair implement tasks"},
		},
		{
			name:    "a responder takes incidents",
			tasks:   []v1alpha1.AgentTask{task("t", class(v1alpha1.ClassIncident))},
			runners: []v1alpha1.Runner{runner("r1", responder())},
			want:    []string{offerT1},
		},
		{
			name:    "a focus that doesn't match",
			tasks:   []v1alpha1.AgentTask{task("t", taskFields("team", "Atlas", "customer", "Acme Corp"))},
			runners: []v1alpha1.Runner{runner("r1", focusOn("team:Bumblebee"))},
			want:    []string{`hold t [focus] no runner's focus matches customer:"Acme Corp" team:Atlas`},
		},
		{
			name:    "a task without fields matches only an empty focus",
			tasks:   []v1alpha1.AgentTask{task("t", taskFields())},
			runners: []v1alpha1.Runner{runner("r1", focusOn("team:Bumblebee"))},
			want:    []string{"hold t [focus] no runner's focus matches a task without fields"},
		},
		{
			name:    "a focus that matches",
			tasks:   []v1alpha1.AgentTask{task("t")},
			runners: []v1alpha1.Runner{runner("r1", focusOn("team:Atlas")), runner("r2", focusOn("team:bumblebee"))},
			want:    []string{offerT2},
		},
		{
			name:    "a missing capability",
			tasks:   []v1alpha1.AgentTask{task("t", requires("docker", "agentlab"))},
			runners: []v1alpha1.Runner{runner("r1", focusOn("team:Bumblebee"), capabilities("docker"))},
			want:    []string{"hold t [capability] no runner with focus team:Bumblebee has docker and agentlab"},
		},
		{
			name:    "every required capability",
			tasks:   []v1alpha1.AgentTask{task("t", requires("docker"))},
			runners: []v1alpha1.Runner{runner("r1", capabilities("agentlab", "docker"))},
			want:    []string{offerT1},
		},
		{
			name:    "a required harness the runner lacks",
			tasks:   []v1alpha1.AgentTask{task("t", requiresHarness("codex"))},
			runners: []v1alpha1.Runner{runner("r1")},
			want:    []string{"hold t [harness] no runner has harness codex"},
		},
		{
			name:    "a harness whose subscription is unknown",
			tasks:   []v1alpha1.AgentTask{task("t")},
			runners: []v1alpha1.Runner{runner("r1", harnesses(claude, "claude-9"))},
			want:    []string{"hold t [harness] no runner has a harness with a subscription"},
		},
		{
			name:    "a runner that just declined isn't offered the task again",
			tasks:   []v1alpha1.AgentTask{task("t", declined("r1", "disk filling up", time.Minute))},
			runners: []v1alpha1.Runner{runner("r1")},
			want:    []string{"hold t [declined] every matching runner declined: r1: disk filling up"},
		},
		{
			name:    "a decline moves the task to another runner",
			tasks:   []v1alpha1.AgentTask{task("t", declined("r1", "disk filling up", time.Minute))},
			runners: []v1alpha1.Runner{runner("r1"), runner("r2")},
			want:    []string{offerT2},
		},
		{
			name:    "a decline older than the backoff no longer counts",
			tasks:   []v1alpha1.AgentTask{task("t", declined("r1", "disk filling up", 11*time.Minute))},
			runners: []v1alpha1.Runner{runner("r1")},
			want:    []string{offerT1},
		},
		{
			name: "slots in use are counted from offered, started and running tasks",
			tasks: []v1alpha1.AgentTask{
				task("offered", phase(v1alpha1.TaskOffered, "r1")),
				task("started", phase(v1alpha1.TaskStarted, "r1")),
				task("running", phase(v1alpha1.TaskRunning, "r1")),
				task("ended", phase(v1alpha1.TaskLost, "r1")),
				task("t"),
			},
			runners: []v1alpha1.Runner{runner("r1", slots(3), focusOn("team:Bumblebee"))},
			want:    []string{"hold t [slot] no runner with focus team:Bumblebee has a free slot: r1 3/3"},
		},
		{
			name:    "no free slot with a required capability",
			tasks:   []v1alpha1.AgentTask{task("busy", phase(v1alpha1.TaskRunning, "r1")), task("t", requires("docker"))},
			runners: []v1alpha1.Runner{runner("r1", capabilities("docker")), runner("r2")},
			want:    []string{"hold t [slot] no free slot with docker: r1 1/1"},
		},
		{
			name:    "a runner with zero slots takes nothing",
			tasks:   []v1alpha1.AgentTask{task("t")},
			runners: []v1alpha1.Runner{runner("r1", slots(0))},
			want:    []string{"hold t [slot] no runner has a free slot: r1 0/0"},
		},
		{
			name: "the reason names only the runners that came closest",
			tasks: []v1alpha1.AgentTask{
				task("busy", phase(v1alpha1.TaskRunning, "r2")),
				task("t"),
			},
			runners: []v1alpha1.Runner{runner("r1", offline()), runner("r2"), runner("r3", purposes("review"))},
			want:    []string{"hold t [slot] no runner has a free slot: r2 1/1"},
		},
		{
			name:    "a runner in another organization never gets the task, and isn't named",
			tasks:   []v1alpha1.AgentTask{task("t")},
			runners: []v1alpha1.Runner{runner("other", runnerNamespace("org-other"), slots(10))},
			want:    []string{"hold t [no_runner] no runner is registered"},
		},
		{
			name:    "each organization's task goes to its own runner",
			tasks:   []v1alpha1.AgentTask{task("other", taskNamespace("org-other")), task("t")},
			runners: []v1alpha1.Runner{runner("r1"), runner("r9", runnerNamespace("org-other"), harnesses())},
			want: []string{
				offerT1,
				"hold other [harness] no runner has a harness with a subscription",
			},
		},
	})
}

func TestPressure(t *testing.T) {
	gh := int32(120)
	runCases(t, []placeCase{
		{
			name:    "no pressure report yet",
			tasks:   []v1alpha1.AgentTask{task("t")},
			runners: []v1alpha1.Runner{runner("r1", noPressure())},
			want:    []string{"hold t [pressure] no matching runner is within its pressure bounds: r1: has not reported its pressure"},
		},
		{
			name:    "the host set busy",
			tasks:   []v1alpha1.AgentTask{task("t")},
			runners: []v1alpha1.Runner{runner("r1", pressure(func(p *v1alpha1.Pressure) { p.Busy = true }))},
			want:    []string{"hold t [pressure] no matching runner is within its pressure bounds: r1: busy, set by its host"},
		},
		{
			name:    "CPU load above its bound",
			tasks:   []v1alpha1.AgentTask{task("t")},
			runners: []v1alpha1.Runner{runner("r1", pressure(func(p *v1alpha1.Pressure) { p.Load = 1.25 }))},
			want:    []string{"hold t [pressure] no matching runner is within its pressure bounds: r1: load 1.25 per CPU above 0.90"},
		},
		{
			name:  "free memory below its bound",
			tasks: []v1alpha1.AgentTask{task("t")},
			runners: []v1alpha1.Runner{runner("r1", pressure(func(p *v1alpha1.Pressure) {
				q := resource.MustParse("512Mi")
				p.FreeMemory = &q
			}))},
			want: []string{"hold t [pressure] no matching runner is within its pressure bounds: r1: free memory 512 MiB below 2 GiB"},
		},
		{
			name:  "free disk below its bound",
			tasks: []v1alpha1.AgentTask{task("t")},
			runners: []v1alpha1.Runner{runner("r1", pressure(func(p *v1alpha1.Pressure) {
				q := resource.MustParse("2.5Gi")
				p.FreeDisk = &q
			}))},
			want: []string{"hold t [pressure] no matching runner is within its pressure bounds: r1: free disk 2.5 GiB below 10 GiB"},
		},
		{
			name:  "a runner's own bound overrides the default",
			tasks: []v1alpha1.AgentTask{task("t")},
			runners: []v1alpha1.Runner{runner("r1", minFreeDisk("1Gi"), pressure(func(p *v1alpha1.Pressure) {
				q := resource.MustParse("2Gi")
				p.FreeDisk = &q
			}))},
			want: []string{offerT1},
		},
		{
			name:    "the host's GitHub budget below its bound",
			tasks:   []v1alpha1.AgentTask{task("t")},
			runners: []v1alpha1.Runner{runner("r1", pressure(func(p *v1alpha1.Pressure) { p.GitHubRemaining = &gh }))},
			want:    []string{"hold t [pressure] no matching runner is within its pressure bounds: r1: host's GitHub budget 120 below 500"},
		},
		{
			name:    "an unknown GitHub budget doesn't hold",
			tasks:   []v1alpha1.AgentTask{task("t")},
			runners: []v1alpha1.Runner{runner("r1", pressure(func(p *v1alpha1.Pressure) { p.GitHubRemaining = nil }))},
			want:    []string{offerT1},
		},
		{
			name:  "pressure moves the task to a calmer runner",
			tasks: []v1alpha1.AgentTask{task("t")},
			runners: []v1alpha1.Runner{
				runner("r1", pressure(func(p *v1alpha1.Pressure) { p.Load = 2 })),
				runner("r2"),
			},
			want: []string{offerT2},
		},
	})
}

func TestPace(t *testing.T) {
	runCases(t, []placeCase{
		{
			name:    "a subscription ahead of pace holds a starting task",
			tasks:   []v1alpha1.AgentTask{task("t")},
			runners: []v1alpha1.Runner{runner("r1")},
			subs:    []v1alpha1.Subscription{subscription(claude1, anthropic, 62, 10)},
			want:    []string{"hold t [pace] subscription claude-1 ahead of pace: 62% of the week used at 50% elapsed"},
		},
		{
			name:    "a continuing task may run ahead of pace within the headroom",
			tasks:   []v1alpha1.AgentTask{task("t", class(v1alpha1.ClassContinuing))},
			runners: []v1alpha1.Runner{runner("r1")},
			subs:    []v1alpha1.Subscription{subscription(claude1, anthropic, 58, 10)},
			want:    []string{offerT1},
		},
		{
			name:    "a short window at its stop holds every class",
			tasks:   []v1alpha1.AgentTask{task("t", class(v1alpha1.ClassIncident))},
			runners: []v1alpha1.Runner{runner("r1")},
			subs:    []v1alpha1.Subscription{subscription(claude1, anthropic, 10, 90)},
			want:    []string{"hold t [pace] subscription claude-1: short window at 90%, stop at 90%"},
		},
		{
			name:    "a runner's second harness takes the task when the first is ahead of pace",
			tasks:   []v1alpha1.AgentTask{task("t")},
			runners: []v1alpha1.Runner{runner("r1", harnesses(claude, claude1, "codex", "openai-1"))},
			subs: []v1alpha1.Subscription{
				subscription(claude1, anthropic, 70, 10),
				subscription("openai-1", "openai", 40, 10),
			},
			want: []string{offerT1Codex},
		},
		{
			name:  "the subscription furthest behind its pace goes first",
			tasks: []v1alpha1.AgentTask{task("t")},
			runners: []v1alpha1.Runner{
				runner("r1", harnesses(claude, claude1)),
				runner("r2", harnesses(claude, "claude-2")),
			},
			subs: []v1alpha1.Subscription{
				subscription(claude1, anthropic, 40, 10),
				subscription("claude-2", anthropic, 20, 10),
			},
			want: []string{"offer t to r2 on claude/claude-2"},
		},
		{
			name:    "a preferred provider goes before one further behind",
			tasks:   []v1alpha1.AgentTask{task("t", prefer(func(p *v1alpha1.TaskPreferences) { p.Provider = anthropic }))},
			runners: []v1alpha1.Runner{runner("r1", harnesses(claude, claude1, "codex", "openai-1"))},
			subs: []v1alpha1.Subscription{
				subscription(claude1, anthropic, 40, 10),
				subscription("openai-1", "openai", 10, 10),
			},
			want: []string{offerT1},
		},
		{
			name:    "a provider to avoid goes last",
			tasks:   []v1alpha1.AgentTask{task("t", prefer(func(p *v1alpha1.TaskPreferences) { p.ProviderOtherThan = "openai" }))},
			runners: []v1alpha1.Runner{runner("r1", harnesses(claude, claude1, "codex", "openai-1"))},
			subs: []v1alpha1.Subscription{
				subscription(claude1, anthropic, 40, 10),
				subscription("openai-1", "openai", 10, 10),
			},
			want: []string{offerT1},
		},
		{
			name:    "a provider to avoid still takes the task when it alone fits",
			tasks:   []v1alpha1.AgentTask{task("t", prefer(func(p *v1alpha1.TaskPreferences) { p.ProviderOtherThan = "openai" }))},
			runners: []v1alpha1.Runner{runner("r1", harnesses(claude, claude1, "codex", "openai-1"))},
			subs: []v1alpha1.Subscription{
				subscription(claude1, anthropic, 80, 10),
				subscription("openai-1", "openai", 10, 10),
			},
			want: []string{offerT1Codex},
		},
		{
			name:    "a paced subscription goes before an unpaced one",
			tasks:   []v1alpha1.AgentTask{task("t")},
			runners: []v1alpha1.Runner{runner("r1", harnesses(claude, "api", "codex", "openai-1"))},
			subs:    []v1alpha1.Subscription{unpaced("api", anthropic), subscription("openai-1", "openai", 49, 10)},
			want:    []string{offerT1Codex},
		},
		{
			name:    "an unpaced subscription takes the task when no paced one fits",
			tasks:   []v1alpha1.AgentTask{task("t")},
			runners: []v1alpha1.Runner{runner("r1", harnesses(claude, "api", "codex", "openai-1"))},
			subs:    []v1alpha1.Subscription{unpaced("api", anthropic), subscription("openai-1", "openai", 60, 10)},
			want:    []string{"offer t to r1 on claude/api"},
		},
		{
			name:  "preferred capabilities go before pace",
			tasks: []v1alpha1.AgentTask{task("t", prefer(func(p *v1alpha1.TaskPreferences) { p.Capabilities = []string{"agentlab"} }))},
			runners: []v1alpha1.Runner{
				runner("r1", harnesses(claude, claude1), capabilities("agentlab")),
				runner("r2", harnesses(claude, "claude-2")),
			},
			subs: []v1alpha1.Subscription{
				subscription(claude1, anthropic, 40, 10),
				subscription("claude-2", anthropic, 0, 0),
			},
			want: []string{offerT1},
		},
		{
			name:  "more free slots break a tie in pace",
			tasks: []v1alpha1.AgentTask{task("t")},
			runners: []v1alpha1.Runner{
				runner("r1", slots(1)),
				runner("r2", slots(3)),
			},
			want: []string{offerT2},
		},
	})
}

func TestReservations(t *testing.T) {
	runCases(t, []placeCase{
		{
			name:  "two runners sharing the last headroom start one task",
			tasks: []v1alpha1.AgentTask{task("a"), task("b")},
			runners: []v1alpha1.Runner{
				runner("r1", harnesses(claude, "shared")),
				runner("r2", harnesses(claude, "shared")),
			},
			subs: []v1alpha1.Subscription{subscription("shared", anthropic, 50, 10)},
			want: []string{
				"offer a to r1 on claude/shared",
				"hold b [pace] no new headroom on shared: 50% of the week used and 1% reserved at 50% elapsed",
			},
		},
		{
			name:    "a reservation newer than the reading survives the late reading",
			tasks:   []v1alpha1.AgentTask{task("offered", phase(v1alpha1.TaskOffered, "r1"), reserved(claude1, 1, 5, time.Minute)), task("t")},
			runners: []v1alpha1.Runner{runner("r1", slots(2))},
			subs:    []v1alpha1.Subscription{subscription(claude1, anthropic, 49.5, 10)},
			want:    []string{"hold t [pace] no new headroom on claude-1: 49.5% of the week used and 1% reserved at 50% elapsed"},
		},
		{
			name:    "a reservation older than the reading is in the reading",
			tasks:   []v1alpha1.AgentTask{task("ended", phase(v1alpha1.TaskSucceeded, "r1"), reserved(claude1, 1, 5, time.Hour)), task("t")},
			runners: []v1alpha1.Runner{runner("r1")},
			subs:    []v1alpha1.Subscription{subscription(claude1, anthropic, 49.5, 10)},
			want:    []string{offerT1},
		},
		{
			name:    "an unpaced subscription reserves nothing",
			tasks:   []v1alpha1.AgentTask{task("a"), task("b")},
			runners: []v1alpha1.Runner{runner("r1", slots(2), harnesses(claude, "api"))},
			subs:    []v1alpha1.Subscription{unpaced("api", anthropic)},
			want:    []string{"offer a to r1 on claude/api", "offer b to r1 on claude/api"},
		},
	})
}

func TestAffinity(t *testing.T) {
	const subj = "giantswarm/beekeeper#1"
	last := []v1alpha1.AgentSession{
		session("s-old", subj, "r1", 3*time.Hour),
		session("s-new", subj, "r2", time.Hour),
		session("s-other", "giantswarm/beekeeper#2", "r1", time.Minute),
	}
	full := task("busy", phase(v1alpha1.TaskRunning, "r2"))
	runCases(t, []placeCase{
		{
			name:     "a continuing task goes to the runner of its subject's last session",
			tasks:    []v1alpha1.AgentTask{task("t", class(v1alpha1.ClassContinuing))},
			runners:  []v1alpha1.Runner{runner("r1", slots(3)), runner("r2")},
			sessions: last,
			want:     []string{offerT2},
		},
		{
			name:     "it waits for that runner while its slot is full",
			tasks:    []v1alpha1.AgentTask{full, task("t", class(v1alpha1.ClassContinuing), queuedAgo(time.Minute))},
			runners:  []v1alpha1.Runner{runner("r1"), runner("r2")},
			sessions: last,
			want:     []string{"hold t [affinity] waiting up to 4m0s for runner r2, the runner of the subject's last session: no free slot (1/1)"},
		},
		{
			name:     "it waits while that runner reconnects",
			tasks:    []v1alpha1.AgentTask{task("t", class(v1alpha1.ClassContinuing), queuedAgo(time.Minute))},
			runners:  []v1alpha1.Runner{runner("r1"), runner("r2", offline())},
			sessions: last,
			want:     []string{"hold t [affinity] waiting up to 4m0s for runner r2, the runner of the subject's last session: not connected"},
		},
		{
			name:     "after the affinity wait any matching runner takes it",
			tasks:    []v1alpha1.AgentTask{full, task("t", class(v1alpha1.ClassContinuing), queuedAgo(5*time.Minute))},
			runners:  []v1alpha1.Runner{runner("r1"), runner("r2")},
			sessions: last,
			want:     []string{offerT1},
		},
		{
			name:     "no wait for a runner that can't take the task at all",
			tasks:    []v1alpha1.AgentTask{task("t", class(v1alpha1.ClassContinuing), kind("review"))},
			runners:  []v1alpha1.Runner{runner("r1"), runner("r2", purposes("implement"))},
			sessions: last,
			want:     []string{offerT1},
		},
		{
			name:     "no wait for a runner that is gone",
			tasks:    []v1alpha1.AgentTask{task("t", class(v1alpha1.ClassContinuing))},
			runners:  []v1alpha1.Runner{runner("r1")},
			sessions: last,
			want:     []string{offerT1},
		},
		{
			name:     "a starting task doesn't follow the last session",
			tasks:    []v1alpha1.AgentTask{task("t")},
			runners:  []v1alpha1.Runner{runner("r1", slots(3)), runner("r2")},
			sessions: last,
			want:     []string{offerT1},
		},
		{
			name:    "a preferred runner applies to any class",
			tasks:   []v1alpha1.AgentTask{task("t", prefer(func(p *v1alpha1.TaskPreferences) { p.Runner = "r2" }))},
			runners: []v1alpha1.Runner{runner("r1", slots(3)), runner("r2")},
			want:    []string{offerT2},
		},
		{
			name: "a preferred runner goes before the last session's",
			tasks: []v1alpha1.AgentTask{task("t", class(v1alpha1.ClassContinuing),
				prefer(func(p *v1alpha1.TaskPreferences) { p.Runner = "r3" }))},
			runners:  []v1alpha1.Runner{runner("r1"), runner("r2"), runner("r3")},
			sessions: last,
			want:     []string{"offer t to r3 on claude/claude-1"},
		},
	})
}

func TestCapacity(t *testing.T) {
	subs := []v1alpha1.Subscription{subscription(claude1, anthropic, 10, 10)}
	probe := task("", taskFields("team", "Bumblebee"))
	cases := []struct {
		name    string
		tasks   []v1alpha1.AgentTask
		runners []v1alpha1.Runner
		probe   v1alpha1.AgentTask
		want    Answer
	}{
		{
			name:    "a free slot names the runner and subscription that would take it",
			runners: []v1alpha1.Runner{runner("r1", focusOn("team:Bumblebee"))},
			probe:   probe,
			want:    Answer{Available: true, Runner: "r1", Harness: claude, Subscription: claude1, Provider: anthropic},
		},
		{
			name:    "a full slot names the gate with its numbers",
			tasks:   []v1alpha1.AgentTask{task("busy", phase(v1alpha1.TaskRunning, "r1"))},
			runners: []v1alpha1.Runner{runner("r1", focusOn("team:Bumblebee"))},
			probe:   probe,
			want:    Answer{Gate: GateSlot, Reason: "no runner with focus team:Bumblebee has a free slot: r1 1/1"},
		},
		{
			name:    "a task already queued takes the slot first",
			tasks:   []v1alpha1.AgentTask{task("queued", class(v1alpha1.ClassRepair))},
			runners: []v1alpha1.Runner{runner("r1", focusOn("team:Bumblebee"))},
			probe:   probe,
			want:    Answer{Gate: GateSlot, Reason: "no runner with focus team:Bumblebee has a free slot: r1 1/1"},
		},
		{
			name:    "a queued task that can't be placed takes nothing",
			tasks:   []v1alpha1.AgentTask{task("queued", requires("docker"))},
			runners: []v1alpha1.Runner{runner("r1")},
			probe:   probe,
			want:    Answer{Available: true, Runner: "r1", Harness: claude, Subscription: claude1, Provider: anthropic},
		},
		{
			name:    "a probe is a starting task, held by pace like one",
			runners: []v1alpha1.Runner{runner("r1")},
			probe: func() v1alpha1.AgentTask {
				p := probe
				p.Spec.Class = ""
				return p
			}(),
			want: Answer{Available: true, Runner: "r1", Harness: claude, Subscription: claude1, Provider: anthropic},
		},
		{
			name:  "no runner",
			probe: probe,
			want:  Answer{Gate: GateNoRunner, Reason: "no runner is registered"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Capacity(Input{Now: now, Tasks: c.tasks, Runners: c.runners, Subscriptions: subs}, DefaultPolicy, c.probe)
			if got != c.want {
				t.Errorf("Capacity() = %+v, want %+v", got, c.want)
			}
		})
	}

	t.Run("a starting probe is held by pace where a continuing one would run", func(t *testing.T) {
		ahead := []v1alpha1.Subscription{subscription(claude1, anthropic, 55, 10)}
		in := Input{Now: now, Runners: []v1alpha1.Runner{runner("r1")}, Subscriptions: ahead}
		got := Capacity(in, DefaultPolicy, probe)
		want := Answer{Gate: GatePace, Reason: "subscription claude-1 ahead of pace: 55% of the week used at 50% elapsed"}
		if got != want {
			t.Errorf("Capacity() = %+v, want %+v", got, want)
		}
	})

	t.Run("Capacity doesn't change its input", func(t *testing.T) {
		tasks := []v1alpha1.AgentTask{task("queued")}
		in := Input{Now: now, Tasks: tasks, Runners: []v1alpha1.Runner{runner("r1")}, Subscriptions: subs}
		Capacity(in, DefaultPolicy, probe)
		if len(in.Tasks) != 1 || in.Tasks[0].Name != "queued" {
			t.Errorf("Capacity changed its input: %v", in.Tasks)
		}
	})
}

func TestPlaceIsPure(t *testing.T) {
	in := Input{
		Now:           now,
		Tasks:         []v1alpha1.AgentTask{task("b"), task("a", class(v1alpha1.ClassRepair))},
		Runners:       []v1alpha1.Runner{runner("r2"), runner("r1")},
		Subscriptions: []v1alpha1.Subscription{subscription(claude1, anthropic, 10, 10)},
	}
	first := render(Place(in, DefaultPolicy))
	for range 10 {
		if got := render(Place(in, DefaultPolicy)); !slices.Equal(got, first) {
			t.Fatalf("Place() is not deterministic: %q, then %q", first, got)
		}
	}
	if in.Tasks[0].Name != "b" || in.Runners[0].Name != "r2" {
		t.Errorf("Place() reordered its input")
	}
}
