// SPDX-License-Identifier: Apache-2.0
// Package inventory defines the shared domain model produced by `assess` and
// consumed by `plan`/`execute`. The inventory is the single source of truth
// that bridges the Compute Engine disk layer and the Kubernetes object layer
// (docs/design.md §3.1, §8).
package inventory

import (
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// DiskScope distinguishes zonal from regional Persistent Disks. It drives the
// strategy decision: regional disks cannot be converted in place and must go
// through snapshot/restore to Hyperdisk Balanced HA (docs/validation-report.md §14).
type DiskScope string

const (
	ScopeZonal    DiskScope = "zonal"
	ScopeRegional DiskScope = "regional"
)

// AccessMode mirrors the Kubernetes PVC access mode.
type AccessMode string

const (
	AccessRWO  AccessMode = "ReadWriteOnce"
	AccessROX  AccessMode = "ReadOnlyMany"
	AccessRWX  AccessMode = "ReadWriteMany"
	AccessRWOP AccessMode = "ReadWriteOncePod"
)

// SourceDisk describes the underlying Compute Engine disk behind a PV.
type SourceDisk struct {
	Name         string    `json:"name" yaml:"name"`
	Type         string    `json:"type" yaml:"type"` // pd-balanced, pd-ssd, pd-standard, hyperdisk-*
	Scope        DiskScope `json:"scope" yaml:"scope"`
	Zone         string    `json:"zone,omitempty" yaml:"zone,omitempty"`
	Region       string    `json:"region,omitempty" yaml:"region,omitempty"`
	ReplicaZones []string  `json:"replicaZones,omitempty" yaml:"replicaZones,omitempty"`
	SizeGi       int64     `json:"sizeGi" yaml:"sizeGi"`
	// FSType is the filesystem of the backing PV (ext4/xfs), read from the CSI
	// source so the migrated PV mounts with the same type.
	FSType string `json:"fsType,omitempty" yaml:"fsType,omitempty"`
	// AlreadyHyperdisk is true when Type is a hyperdisk-* variant; no storage
	// migration is needed, only an optional node-pool move and re-tune.
	AlreadyHyperdisk bool `json:"alreadyHyperdisk" yaml:"alreadyHyperdisk"`
}

// GitOpsOwner records which GitOps controller manages a workload and where its
// manifests live (docs/design.md §9.4).
type GitOpsOwner struct {
	Controller string `json:"controller" yaml:"controller"` // argocd|flux|configsync|none
	Owner      string `json:"owner,omitempty" yaml:"owner,omitempty"`
	Repo       string `json:"repo,omitempty" yaml:"repo,omitempty"`
	Path       string `json:"path,omitempty" yaml:"path,omitempty"`
}

// OperatorRef records the root CRD owning a workload, if any (docs/design.md §2.3).
type OperatorRef struct {
	// GVK is the group/version/kind of the root Custom Resource, e.g.
	// "Cluster.postgresql.cnpg.io".
	GVK string `json:"gvk" yaml:"gvk"`
	// Name of the root Custom Resource.
	Name string `json:"name" yaml:"name"`
	// Known is true when the GVK is in the operator registry; unknown
	// operators must be stopped for SME review.
	Known bool `json:"known" yaml:"known"`
}

// SizingInfo carries the observed usage and the resulting recommendation.
type SizingInfo struct {
	ObservedP99IOPS   int64  `json:"observedP99Iops,omitempty" yaml:"observedP99Iops,omitempty"`
	ObservedPeakIOPS  int64  `json:"observedPeakIops,omitempty" yaml:"observedPeakIops,omitempty"`
	ObservedPeakMiBps int64  `json:"observedPeakMiBps,omitempty" yaml:"observedPeakMiBps,omitempty"`
	RecommendedIOPS   int64  `json:"recommendedIops,omitempty" yaml:"recommendedIops,omitempty"`
	RecommendedMiBps  int64  `json:"recommendedMiBps,omitempty" yaml:"recommendedMiBps,omitempty"`
	RecommendedTier   string `json:"recommendedTier,omitempty" yaml:"recommendedTier,omitempty"`
	Confidence        string `json:"confidence" yaml:"confidence"`
}

// Volume is one PVC/PV/disk triple plus everything `assess` correlated about it.
type Volume struct {
	Namespace         string       `json:"namespace" yaml:"namespace"`
	Workload          string       `json:"workload" yaml:"workload"`         // owning Deployment/StatefulSet
	WorkloadKind      string       `json:"workloadKind" yaml:"workloadKind"` // Deployment|StatefulSet|...
	PVC               string       `json:"pvc" yaml:"pvc"`
	PV                string       `json:"pv" yaml:"pv"`
	StorageClass      string       `json:"storageClass" yaml:"storageClass"`
	Provisioner       string       `json:"provisioner" yaml:"provisioner"`
	AccessMode        AccessMode   `json:"accessMode" yaml:"accessMode"`
	VolumeBindingMode string       `json:"volumeBindingMode,omitempty" yaml:"volumeBindingMode,omitempty"`
	NodePool          string       `json:"nodePool" yaml:"nodePool"`
	MachineFamily     string       `json:"machineFamily" yaml:"machineFamily"` // n2|n2d|n4|n4d|...
	Source            SourceDisk   `json:"sourceDisk" yaml:"sourceDisk"`
	Operator          *OperatorRef `json:"operator,omitempty" yaml:"operator,omitempty"`
	GitOps            *GitOpsOwner `json:"gitops,omitempty" yaml:"gitops,omitempty"`
	Sizing            SizingInfo   `json:"sizing" yaml:"sizing"`
	// StatefulSetOrdinal is set when the PVC came from a volumeClaimTemplate.
	StatefulSetOrdinal *int `json:"statefulSetOrdinal,omitempty" yaml:"statefulSetOrdinal,omitempty"`
}

// Inventory is the full assess output: a readable report and the input to plan.
type Inventory struct {
	Cluster     string    `json:"cluster" yaml:"cluster"`
	Project     string    `json:"project" yaml:"project"`
	Location    string    `json:"location" yaml:"location"`
	GeneratedAt time.Time `json:"generatedAt" yaml:"generatedAt"`
	Volumes     []Volume  `json:"volumes" yaml:"volumes"`
}

// MarshalYAML serializes the inventory to YAML bytes.
func (inv Inventory) MarshalYAML() ([]byte, error) {
	return yaml.Marshal(inv)
}

// LoadYAML reads an inventory from a YAML file.
func LoadYAML(path string) (Inventory, error) {
	b, err := os.ReadFile(path) // #nosec G304 -- path is user-supplied input by design
	if err != nil {
		return Inventory{}, fmt.Errorf("read inventory %s: %w", path, err)
	}
	var inv Inventory
	if err := yaml.Unmarshal(b, &inv); err != nil {
		return Inventory{}, fmt.Errorf("unmarshal inventory: %w", err)
	}
	return inv, nil
}
