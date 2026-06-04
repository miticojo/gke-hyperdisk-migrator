// Package plan defines the versionable migration plan artifact (docs/design.md
// §7, §9.6) and generates it from an inventory. The plan is what a human reviews
// and approves in a PR before any execution.
package plan

import "time"

// ItemStatus tracks per-item progress so execute is resumable (docs/design.md §7).
type ItemStatus string

const (
	StatusPlanned    ItemStatus = "planned"
	StatusInProgress ItemStatus = "in-progress"
	StatusMigrated   ItemStatus = "migrated"
	StatusVerified   ItemStatus = "verified"
	StatusRolledBack ItemStatus = "rolled-back"
	StatusCleaned    ItemStatus = "cleaned"
	// StatusManualReview marks items the classifier refused to automate.
	StatusManualReview ItemStatus = "manual-review"
)

// Defaults are plan-wide defaults applied to every item unless overridden.
type Defaults struct {
	Strategy       string `yaml:"strategy"`
	TargetNodePool string `yaml:"targetNodePool"`
	HeadroomPct    int    `yaml:"headroomPct"`
}

// Scope is the rollout selector (docs/design.md §2.2).
type Scope struct {
	Type     string `yaml:"type"` // pvc|workload|namespace|label|nodepool|cluster
	Selector string `yaml:"selector,omitempty"`
}

// Rollout captures blast-radius controls, user-chosen with conservative defaults.
type Rollout struct {
	Scope          Scope    `yaml:"scope"`
	Waves          []string `yaml:"waves,omitempty"`
	Sequencing     string   `yaml:"sequencing"` // canary|risk-waves|nodepool-drain
	MaxConcurrent  int      `yaml:"maxConcurrent"`
	DrainNodePools []string `yaml:"drainNodePools,omitempty"`
}

// PerfTier is a named VolumeAttributesClass profile in the plan.
type PerfTier struct {
	Name            string `yaml:"name"`
	IOPS            int64  `yaml:"iops"`
	ThroughputMiBps int64  `yaml:"throughputMiBps"`
}

// SourceDisk is the plan's view of the source disk.
type SourceDisk struct {
	Name         string   `yaml:"name"`
	Type         string   `yaml:"type"`
	Scope        string   `yaml:"scope"`
	Zone         string   `yaml:"zone,omitempty"`
	Region       string   `yaml:"region,omitempty"`
	ReplicaZones []string `yaml:"replicaZones,omitempty"`
	SizeGi       int64    `yaml:"sizeGi"`
}

// Target is the desired post-migration state.
type Target struct {
	DiskType string `yaml:"diskType"`
	Tier     string `yaml:"tier"`
	NodePool string `yaml:"nodePool"`
}

// Sizing is the plan's record of the sizing recommendation.
type Sizing struct {
	ObservedP99IOPS int64  `yaml:"observedP99Iops,omitempty"`
	ObservedPeakMiBps int64 `yaml:"observedPeakMiBps,omitempty"`
	RecommendedTier string `yaml:"recommendedTier,omitempty"`
	Confidence      string `yaml:"confidence"`
}

// Gates are the user-provided hook scripts run as blocking gates.
type Gates struct {
	AppConsistencyHook string `yaml:"appConsistencyHook,omitempty"`
	HealthHook         string `yaml:"healthHook,omitempty"`
}

// GitOpsPatch is a single ordered K8s change to be committed as a PR.
type GitOpsPatch struct {
	ID     string         `yaml:"id"`
	Change map[string]any `yaml:"change"`
}

// GitOps is the per-item GitOps coordination block (docs/design.md §9.6).
type GitOps struct {
	Controller         string        `yaml:"controller"` // argocd|flux|configsync|none
	Owner              string        `yaml:"owner,omitempty"`
	Mode               string        `yaml:"mode,omitempty"` // pr|suspend
	Repo               string        `yaml:"repo,omitempty"`
	Path               string        `yaml:"path,omitempty"`
	Patches            []GitOpsPatch `yaml:"patches,omitempty"`
	ReconcileTimeoutSec int          `yaml:"reconcileTimeoutSec,omitempty"`
}

// Item is one migration unit: a single PVC (the fixed atomic unit, §2.2).
type Item struct {
	Namespace    string      `yaml:"namespace"`
	Workload     string      `yaml:"workload"`
	WorkloadKind string      `yaml:"workloadKind,omitempty"`
	PVC          string      `yaml:"pvc"`
	PV           string      `yaml:"pv"`
	SourceDisk   SourceDisk  `yaml:"sourceDisk"`
	Target       Target      `yaml:"target"`
	Sizing       Sizing      `yaml:"sizing"`
	Strategy     string      `yaml:"strategy"`
	SnapshotName string      `yaml:"snapshotName,omitempty"`
	Gates        Gates       `yaml:"gates,omitempty"`
	GitOps       *GitOps     `yaml:"gitops,omitempty"`
	Status       ItemStatus  `yaml:"status"`
	// Reason carries the classifier justification, especially for manual-review.
	Reason string `yaml:"reason,omitempty"`
}

// Plan is the top-level versionable artifact.
type Plan struct {
	APIVersion       string     `yaml:"apiVersion"`
	Cluster          string     `yaml:"cluster"`
	Project          string     `yaml:"project"`
	Location         string     `yaml:"location"`
	GeneratedAt      time.Time  `yaml:"generatedAt"`
	Defaults         Defaults   `yaml:"defaults"`
	Rollout          Rollout    `yaml:"rollout"`
	PerformanceTiers []PerfTier `yaml:"performanceTiers"`
	Items            []Item     `yaml:"items"`
}

// CurrentAPIVersion is the plan schema version, for forward compatibility.
const CurrentAPIVersion = "migrator.gke.io/v1alpha1"
