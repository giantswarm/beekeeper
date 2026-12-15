package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TaskClass orders agent tasks for placement: incidents first, then repairs,
// then work that continues something already started, then new work.
// +kubebuilder:validation:Enum=incident;repair;continuing;starting
type TaskClass string

const (
	// ClassIncident is an incident's investigation or repair.
	ClassIncident TaskClass = "incident"
	// ClassRepair repairs something broken, such as a red main branch.
	ClassRepair TaskClass = "repair"
	// ClassContinuing continues work a session already started, such as a
	// fix for review findings or a second attempt.
	ClassContinuing TaskClass = "continuing"
	// ClassStarting starts new work.
	ClassStarting TaskClass = "starting"
)

// Classes lists the task classes in placement order.
var Classes = []TaskClass{ClassIncident, ClassRepair, ClassContinuing, ClassStarting}

// Rank is the class's place in the placement order, 0 first. An unknown
// class ranks after every known one.
func (c TaskClass) Rank() int {
	for i, k := range Classes {
		if c == k {
			return i
		}
	}
	return len(Classes)
}

// Valid reports whether c is one of the known classes.
func (c TaskClass) Valid() bool { return c.Rank() < len(Classes) }

// FinishesWork reports whether the class finishes work that has already
// started, which may run ahead of a subscription's pace up to its headroom.
func (c TaskClass) FinishesWork() bool { return c.Valid() && c != ClassStarting }

// RunnerKind says where a runner runs.
// +kubebuilder:validation:Enum=local;cluster;responder
type RunnerKind string

const (
	// RunnerLocal runs on a laptop, a build machine or a personal machine.
	RunnerLocal RunnerKind = "local"
	// RunnerCluster runs in a cluster and starts platform sessions only.
	RunnerCluster RunnerKind = "cluster"
	// RunnerResponder takes only incident tasks for the installations its
	// host covers.
	RunnerResponder RunnerKind = "responder"
)

// Progress is what a session has done so far, as its runner reports it.
type Progress struct {
	// Turns is the number of agent turns.
	// +optional
	Turns int32 `json:"turns,omitempty"`
	// ToolCalls is the number of tool calls the agent made.
	// +optional
	ToolCalls int32 `json:"toolCalls,omitempty"`
	// Pushes is the number of pushes to GitHub.
	// +optional
	Pushes int32 `json:"pushes,omitempty"`
	// Tokens is the number of model tokens used.
	// +optional
	Tokens int64 `json:"tokens,omitempty"`
	// FirstPushAt is when the session first pushed to GitHub.
	// +optional
	FirstPushAt *metav1.Time `json:"firstPushAt,omitempty"`
	// UpdatedAt is when the runner last reported progress.
	// +optional
	UpdatedAt *metav1.Time `json:"updatedAt,omitempty"`
}

// Result is the structured result a session ends with. Every field but the
// summary is the task kind's to fill: a review returns its record and
// proofs, a test its verdict, a bisect its culprit.
type Result struct {
	// Summary says in a few sentences what the session did.
	// +optional
	Summary string `json:"summary,omitempty"`
	// Commits are the SHAs the session pushed.
	// +optional
	Commits []string `json:"commits,omitempty"`
	// Findings are problems the agent found outside its task.
	// +optional
	Findings []string `json:"findings,omitempty"`
	// Questions are what the agent needs a person to answer.
	// +optional
	Questions []string `json:"questions,omitempty"`
	// Head is the SHA of the branch's head the session leaves: its last
	// push, or, if it pushed nothing, the head it reviewed or tested.
	// +optional
	Head string `json:"head,omitempty"`
	// Verdict is the session's verdict on its task, such as approved or
	// changed for a test, or proven for a proof.
	// +optional
	Verdict string `json:"verdict,omitempty"`
	// Record is the review record, in Markdown, for the pull request.
	// +optional
	Record string `json:"record,omitempty"`
	// Proofs are the proof plan as the session confirmed it: one proof per
	// acceptance criterion.
	// +optional
	Proofs []Proof `json:"proofs,omitempty"`
	// Culprit is the SHA of the commit a bisect found to have broken the
	// branch.
	// +optional
	Culprit string `json:"culprit,omitempty"`
}

// Proof is how one acceptance criterion is to be proven.
type Proof struct {
	// Item is the acceptance criterion.
	Item Criterion `json:"item"`
	// Answer is the proof, such as ci, tester, alert-window or agent.
	Answer string `json:"answer"`
}

// Criterion is one acceptance criterion of a subject's spec.
type Criterion struct {
	// Text is the criterion as the spec writes it.
	Text string `json:"text"`
	// Proof is the proof the spec names for it, if any.
	// +optional
	Proof string `json:"proof,omitempty"`
}

// Pressure is the load on a runner's machine, as the runner reports it
// whenever it changes.
type Pressure struct {
	// Load is the one-minute load average divided by the number of CPUs.
	// +optional
	Load float64 `json:"load,omitempty"`
	// FreeMemory is the memory available to new work.
	// +optional
	FreeMemory *resource.Quantity `json:"freeMemory,omitempty"`
	// FreeDisk is the free space where the runner keeps its workspaces.
	// +optional
	FreeDisk *resource.Quantity `json:"freeDisk,omitempty"`
	// GitHubRemaining is the host's remaining GitHub API budget, since
	// agents push and read as the host. Unset means unknown.
	// +optional
	GitHubRemaining *int32 `json:"gitHubRemaining,omitempty"`
	// Busy is set by the host to take no new work.
	// +optional
	Busy bool `json:"busy,omitempty"`
	// ObservedAt is when the runner measured this.
	// +optional
	ObservedAt *metav1.Time `json:"observedAt,omitempty"`
}

// PressureLimits are the bounds a runner's pressure must be within for it to
// get an offer. An unset limit takes Beekeeper's default.
type PressureLimits struct {
	// MaxLoad is the highest load per CPU.
	// +optional
	MaxLoad *float64 `json:"maxLoad,omitempty"`
	// MinFreeMemory is the least free memory.
	// +optional
	MinFreeMemory *resource.Quantity `json:"minFreeMemory,omitempty"`
	// MinFreeDisk is the least free disk.
	// +optional
	MinFreeDisk *resource.Quantity `json:"minFreeDisk,omitempty"`
	// MinGitHubRemaining is the least remaining GitHub budget of the host.
	// +optional
	MinGitHubRemaining *int32 `json:"minGitHubRemaining,omitempty"`
}
