// SPDX-License-Identifier: Apache-2.0
// Package verify implements post-migration verification (docs/design.md §3.4):
// pod Running on target pool, SuccessfulAttachVolume event, disk type assertion,
// and pluggable health hook.
package verify

import (
	"context"
	"fmt"
	"os/exec"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/gcp"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/k8s"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
)

// Result captures the verification outcome for one item.
type Result struct {
	Item             plan.Item
	PodRunning       bool
	Attached         bool
	CorrectDiskType  bool
	HealthHookPassed bool
	Errors           []string
	Passed           bool
}

// Options configures verification.
type Options struct {
	HealthHook string
	Timeout    time.Duration
}

// Run verifies all items in a plan that are in StatusMigrated or StatusVerified.
func Run(ctx context.Context, kc *k8s.Client, compute *gcp.Compute, p plan.Plan, opts Options) (plan.Plan, []Result, error) {
	if opts.Timeout == 0 {
		opts.Timeout = 5 * time.Minute
	}
	results := make([]Result, 0, len(p.Items))
	for i, item := range p.Items {
		if item.Status != plan.StatusMigrated && item.Status != plan.StatusVerified {
			continue
		}
		claim := item.PVC
		if item.Strategy == "copy-migrate" && item.WorkloadKind != "StatefulSet" {
			claim = item.PVC + "-hd"
		}
		r := verifyItem(ctx, kc, compute, &p.Items[i], claim, opts)
		results = append(results, r)
		if r.Passed {
			p.Items[i].Status = plan.StatusVerified
		}
	}
	return p, results, nil
}

func verifyItem(ctx context.Context, kc *k8s.Client, compute *gcp.Compute, item *plan.Item, claim string, opts Options) Result {
	r := Result{Item: *item}

	// 1. Pod Running on target pool.
	pods, err := kc.ListPodsForPVC(ctx, item.Namespace, claim)
	if err != nil {
		r.Errors = append(r.Errors, fmt.Sprintf("list pods: %v", err))
		return r
	}
	poolOK := true
	for _, pod := range pods {
		if pod.Status.Phase == corev1.PodRunning {
			r.PodRunning = true
			pool, _, err := kc.GetNodePool(ctx, pod.Spec.NodeName)
			if err == nil && pool != "" {
				if item.Target.NodePool != "" && pool != item.Target.NodePool {
					poolOK = false
					r.Errors = append(r.Errors, fmt.Sprintf("pod on pool %q, expected %q", pool, item.Target.NodePool))
				}
			}
			break
		}
	}
	if !r.PodRunning {
		r.Errors = append(r.Errors, fmt.Sprintf("no Running pod found for claim %s/%s", item.Namespace, claim))
	}

	// 2. SuccessfulAttachVolume event.
	attached, err := kc.HasSuccessfulAttach(ctx, item.Namespace, claim)
	if err != nil {
		r.Errors = append(r.Errors, fmt.Sprintf("check attach: %v", err))
	}
	r.Attached = attached
	if !attached {
		r.Errors = append(r.Errors, "no SuccessfulAttachVolume event")
	}

	// 3. Disk type is Hyperdisk.
	if err := checkDiskType(ctx, compute, item); err != nil {
		r.Errors = append(r.Errors, fmt.Sprintf("disk type: %v", err))
	} else {
		r.CorrectDiskType = true
	}

	// 4. Health hook.
	r.HealthHookPassed = true
	if opts.HealthHook != "" {
		cmd := exec.CommandContext(ctx, opts.HealthHook) // #nosec G204 -- fixed tool/user-supplied hook, positional args, no shell
		out, err := cmd.CombinedOutput()
		if err != nil {
			r.HealthHookPassed = false
			r.Errors = append(r.Errors, fmt.Sprintf("health hook: %v: %s", err, string(out)))
		}
	}

	r.Passed = r.PodRunning && poolOK && r.Attached && r.CorrectDiskType && r.HealthHookPassed
	return r
}

func checkDiskType(ctx context.Context, compute *gcp.Compute, item *plan.Item) error {
	// Copy-Migrate creates a NEW Hyperdisk; the source PD stays intact, so we
	// must assert the type of the target disk, not the source. Convert mutates
	// the source disk in place, so its name is unchanged.
	diskName := item.SourceDisk.Name
	if item.Strategy == "copy-migrate" {
		diskName = targetDiskName(item.PV, item.SourceDisk.Name)
	}

	var di gcp.DiskInfo
	var err error
	if item.SourceDisk.Scope == "regional" {
		di, err = compute.GetRegionalDisk(ctx, item.SourceDisk.Region, diskName)
	} else {
		di, err = compute.GetZonalDisk(ctx, item.SourceDisk.Zone, diskName)
	}
	if err != nil {
		return fmt.Errorf("get disk: %w", err)
	}
	if !di.AlreadyHyperdisk() {
		return fmt.Errorf("disk %s is type %q, expected hyperdisk-*", diskName, di.Type)
	}
	return nil
}

// targetDiskName mirrors execute.targetDiskName: the new Hyperdisk is named
// "<source-pv>-hd" (or "<source-disk>-hd" if the PV name is empty).
func targetDiskName(pvName, diskName string) string {
	if pvName != "" {
		return pvName + "-hd"
	}
	return diskName + "-hd"
}

// WaitForRunning polls until the pod is Running on the target pool, with timeout.
func WaitForRunning(ctx context.Context, kc *k8s.Client, namespace, workload, claim, nodePool string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		pods, err := kc.ListPodsForPVC(ctx, namespace, claim)
		if err != nil {
			return err
		}
		for _, p := range pods {
			if p.Status.Phase != corev1.PodRunning || p.Spec.NodeName == "" {
				continue
			}
			pool, _, err := kc.GetNodePool(ctx, p.Spec.NodeName)
			if err == nil && pool == nodePool {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout waiting for %s/%s on pool %s", namespace, workload, nodePool)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

// IsHyperdisk reports whether the item's disk is a hyperdisk-* type.
func IsHyperdisk(ctx context.Context, compute *gcp.Compute, item *plan.Item) (bool, error) {
	var di gcp.DiskInfo
	var err error
	if item.SourceDisk.Scope == "regional" {
		di, err = compute.GetRegionalDisk(ctx, item.SourceDisk.Region, item.SourceDisk.Name)
	} else {
		di, err = compute.GetZonalDisk(ctx, item.SourceDisk.Zone, item.SourceDisk.Name)
	}
	if err != nil {
		return false, err
	}
	return di.AlreadyHyperdisk(), nil
}
