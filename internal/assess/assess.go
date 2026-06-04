// SPDX-License-Identifier: Apache-2.0
// Package assess builds a read-only inventory of the cluster's volumes by
// correlating Kubernetes objects with their backing Compute Engine disks and
// observed usage (docs/design.md §3.1). It performs no writes.
package assess

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/gcp"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/gitops"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/inventory"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/k8s"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/operator"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/sizing"
)

// Options configures an assessment run.
type Options struct {
	Cluster       string
	Project       string
	Location      string
	Namespace     string // empty = all namespaces
	HeadroomPct   int
	MetricsWindow time.Duration // Cloud Monitoring lookback window
	// TargetVMCap is the per-VM performance ceiling of the target N4 machine,
	// used to clamp the recommendation. Zero means unconstrained (only the
	// per-volume max applies); `tune` can correct drift later.
	TargetVMCap sizing.VMCap
}

// Run produces the inventory. compute and metrics may be nil to skip cloud
// correlation/sizing (useful for offline inspection), in which case disk scope
// is inferred from the PV volumeHandle only and sizing is left low-confidence.
func Run(ctx context.Context, kc *k8s.Client, compute *gcp.Compute, metrics *gcp.Metrics, opts Options) (inventory.Inventory, error) {
	if opts.MetricsWindow == 0 {
		opts.MetricsWindow = 14 * 24 * time.Hour
	}
	inv := inventory.Inventory{
		Cluster:     opts.Cluster,
		Project:     opts.Project,
		Location:    opts.Location,
		GeneratedAt: time.Now().UTC(),
	}

	pvcs, err := kc.ListPVCs(ctx, opts.Namespace)
	if err != nil {
		return inv, err
	}

	for i := range pvcs {
		vol, err := assessPVC(ctx, kc, compute, metrics, opts, &pvcs[i])
		if err != nil {
			return inv, fmt.Errorf("assess pvc %s/%s: %w", pvcs[i].Namespace, pvcs[i].Name, err)
		}
		inv.Volumes = append(inv.Volumes, vol)
	}
	return inv, nil
}

func assessPVC(ctx context.Context, kc *k8s.Client, compute *gcp.Compute, metrics *gcp.Metrics, opts Options, pvc *corev1.PersistentVolumeClaim) (inventory.Volume, error) {
	vol := inventory.Volume{
		Namespace:    pvc.Namespace,
		PVC:          pvc.Name,
		PV:           pvc.Spec.VolumeName,
		StorageClass: derefSC(pvc.Spec.StorageClassName),
		Sizing:       inventory.SizingInfo{Confidence: sizing.ConfidenceLow},
	}
	if len(pvc.Spec.AccessModes) > 0 {
		vol.AccessMode = inventory.AccessMode(pvc.Spec.AccessModes[0])
	}

	// PV → CSI volumeHandle → disk identity + scope.
	if vol.PV != "" {
		pv, err := kc.GetPV(ctx, vol.PV)
		if err == nil && pv.Spec.CSI != nil {
			vol.Provisioner = pv.Spec.CSI.Driver
			vol.Source.FSType = pv.Spec.CSI.FSType
			parseVolumeHandle(pv.Spec.CSI.VolumeHandle, &vol.Source)
		}
	}

	// StorageClass → provisioner / binding mode.
	if vol.StorageClass != "" {
		if sc, err := kc.GetStorageClass(ctx, vol.StorageClass); err == nil {
			vol.Provisioner = sc.Provisioner
			if sc.VolumeBindingMode != nil {
				vol.VolumeBindingMode = string(*sc.VolumeBindingMode)
			}
		}
	}

	// Owning workload + node pool + machine family via a mounting pod.
	if err := correlateWorkload(ctx, kc, pvc, &vol); err != nil {
		return vol, err
	}

	// Compute disk: type / scope / already-hyperdisk.
	if compute != nil && vol.Source.Name != "" {
		if err := correlateDisk(ctx, compute, &vol); err != nil {
			return vol, err
		}
	}

	// Sizing from Monitoring.
	if metrics != nil && vol.Source.Name != "" && !vol.Source.AlreadyHyperdisk {
		correlateSizing(ctx, metrics, opts, &vol)
	}

	return vol, nil
}

// parseVolumeHandle extracts disk identity and scope from a CSI volume handle:
//
//	projects/P/zones/Z/disks/N      → zonal
//	projects/P/regions/R/disks/N    → regional
func parseVolumeHandle(handle string, src *inventory.SourceDisk) {
	parts := strings.Split(handle, "/")
	for i := 0; i+1 < len(parts); i++ {
		switch parts[i] {
		case "zones":
			src.Scope = inventory.ScopeZonal
			src.Zone = parts[i+1]
		case "regions":
			src.Scope = inventory.ScopeRegional
			src.Region = parts[i+1]
		case "disks":
			src.Name = parts[i+1]
		}
	}
}

func correlateWorkload(ctx context.Context, kc *k8s.Client, pvc *corev1.PersistentVolumeClaim, vol *inventory.Volume) error {
	pods, err := kc.ListPodsForPVC(ctx, pvc.Namespace, pvc.Name)
	if err != nil {
		return err
	}
	if len(pods) == 0 {
		// Scaled to zero or orphan PVC: infer STS ordinal from PVC name.
		inferStatefulSetFromPVCName(pvc.Name, vol)
		return nil
	}
	pod := pods[0]
	if pod.Spec.NodeName != "" {
		pool, machine, err := kc.GetNodePool(ctx, pod.Spec.NodeName)
		if err == nil {
			vol.NodePool = pool
			vol.MachineFamily = machineFamily(machine)
		}
	}

	// Owning controller (top-level workload) + operator + gitops.
	ownerRefs := pod.OwnerReferences
	kind, name := topWorkload(ownerRefs)
	vol.Workload = name
	vol.WorkloadKind = kind
	if kind == "StatefulSet" {
		inferStatefulSetFromPVCName(pvc.Name, vol)
	}

	// Operator detection via owner chain.
	gvk, opName, err := kc.RootOwner(ctx, pvc.Namespace, ownerRefs)
	if err == nil && gvk != "" {
		vol.Operator = &inventory.OperatorRef{GVK: gvk, Name: opName, Known: operator.Known(gvk)}
	}

	// GitOps detection: Config Sync / ArgoCD / Flux stamp their labels and
	// annotations on the WORKLOAD object (Deployment), not on the pod, so detect
	// from the owning Deployment's metadata. Falls back to pod metadata.
	dLabels, dAnnotations := pod.Labels, pod.Annotations
	srcPath := ""
	if kind == "Deployment" && name != "" {
		if d, derr := kc.GetDeployment(ctx, pvc.Namespace, name); derr == nil {
			dLabels, dAnnotations = d.Labels, d.Annotations
			srcPath = d.Annotations["configmanagement.gke.io/source-path"]
		}
	}
	owner := gitops.Detect(dLabels, dAnnotations)
	if owner.Controller != gitops.None {
		g := &inventory.GitOpsOwner{Controller: string(owner.Controller), Owner: owner.Owner}
		switch owner.Controller {
		case gitops.ConfigSync:
			// Path = directory of the managing manifest; Repo from the RootSync.
			if srcPath != "" {
				g.Path = pathDir(srcPath)
			}
			if repo, rerr := kc.GetRootSyncRepo(ctx); rerr == nil {
				g.Repo = repo
			}
			if g.Owner == "" {
				g.Owner = "root-sync"
			}
		case gitops.Flux:
			// Owner is "ns/name" of the Kustomization; resolve its repo + path.
			ons, oname := splitGitOpsOwner(owner.Owner)
			if oname != "" {
				if repo, path, ferr := kc.GetFluxRepoPath(ctx, ons, oname); ferr == nil {
					g.Repo = repo
					g.Path = path
				}
			}
		}
		vol.GitOps = g
	}
	return nil
}

// pathDir returns the directory portion of a manifest source path
// (e.g. "config/deployment.yaml" → "config").
func pathDir(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[:i]
	}
	return ""
}

// splitGitOpsOwner splits a "namespace/name" owner string.
func splitGitOpsOwner(owner string) (ns, name string) {
	if i := strings.Index(owner, "/"); i >= 0 {
		return owner[:i], owner[i+1:]
	}
	return "", owner
}

// topWorkload resolves a pod's controller to a workload kind/name. A ReplicaSet
// owner is reported as its Deployment by trimming the trailing RS hash suffix
// (best-effort: GKE names RS as <deployment>-<hash>).
func topWorkload(refs []metav1.OwnerReference) (kind, name string) {
	for i := range refs {
		if refs[i].Controller != nil && *refs[i].Controller {
			k, n := refs[i].Kind, refs[i].Name
			if k == "ReplicaSet" {
				if idx := strings.LastIndex(n, "-"); idx > 0 {
					return "Deployment", n[:idx]
				}
			}
			return k, n
		}
	}
	if len(refs) > 0 {
		return refs[0].Kind, refs[0].Name
	}
	return "", ""
}

// inferStatefulSetFromPVCName parses the conventional volumeClaimTemplate name
// "<template>-<sts>-<ordinal>" to recover the owning StatefulSet and ordinal
// when no running pod is available to trace.
func inferStatefulSetFromPVCName(pvcName string, vol *inventory.Volume) {
	idx := strings.LastIndex(pvcName, "-")
	if idx <= 0 || idx == len(pvcName)-1 {
		return
	}
	ordStr := pvcName[idx+1:]
	ord := 0
	for _, r := range ordStr {
		if r < '0' || r > '9' {
			return // not a numeric ordinal suffix
		}
		ord = ord*10 + int(r-'0')
	}
	vol.StatefulSetOrdinal = &ord
	if vol.WorkloadKind == "" {
		vol.WorkloadKind = "StatefulSet"
	}
}

func correlateDisk(ctx context.Context, compute *gcp.Compute, vol *inventory.Volume) error {
	var di gcp.DiskInfo
	var err error
	switch vol.Source.Scope {
	case inventory.ScopeRegional:
		di, err = compute.GetRegionalDisk(ctx, vol.Source.Region, vol.Source.Name)
	default:
		di, err = compute.GetZonalDisk(ctx, vol.Source.Zone, vol.Source.Name)
	}
	if err != nil {
		return err
	}
	vol.Source.Type = di.Type
	vol.Source.SizeGi = di.SizeGb
	vol.Source.ReplicaZones = di.ReplicaZones
	vol.Source.AlreadyHyperdisk = di.AlreadyHyperdisk()
	return nil
}

func correlateSizing(ctx context.Context, metrics *gcp.Metrics, opts Options, vol *inventory.Volume) {
	obs, err := metrics.ObservedUsage(ctx, vol.Source.Name, opts.MetricsWindow)
	if err != nil {
		// Metrics failure must not fail assess: fall back to low confidence.
		vol.Sizing.Confidence = sizing.ConfidenceLow
		return
	}
	rec := sizing.Recommend(obs, opts.HeadroomPct, opts.TargetVMCap)
	vol.Sizing.ObservedP99IOPS = obs.P99IOPS
	vol.Sizing.ObservedPeakIOPS = obs.PeakIOPS
	vol.Sizing.ObservedPeakMiBps = obs.PeakThroughputMiBps
	vol.Sizing.RecommendedIOPS = rec.IOPS
	vol.Sizing.RecommendedMiBps = rec.ThroughputMiBps
	vol.Sizing.Confidence = rec.Confidence
}

func derefSC(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func machineFamily(instanceType string) string {
	// instanceType like "n2-standard-2" → "n2"
	if i := strings.Index(instanceType, "-"); i > 0 {
		return instanceType[:i]
	}
	return instanceType
}
