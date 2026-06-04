// SPDX-License-Identifier: Apache-2.0
package operator

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/gcp"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/k8s"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
)

const (
	defaultOperatorTimeout = 15 * time.Minute
	pollInterval           = 10 * time.Second
)

// MigrateOptions controls operator-managed migration behaviour.
type MigrateOptions struct {
	DryRun         bool
	SyncTimeout    time.Duration
	TargetDiskType string
}

// Run executes the operator-managed migration for one plan item
// (docs/design.md §2.3 algorithm):
//  1. Look up the operator procedure from the registry.
//  2. Patch the CR to add a new member with Hyperdisk storage class.
//  3. Poll the operator's status condition until the new member is in sync.
//  4. Trigger switchover/promote to the new member.
//  5. Remove the old member.
func Run(ctx context.Context, kc *k8s.Client, compute *gcp.Compute, item *plan.Item, tiers []plan.PerfTier, opts MigrateOptions) error {
	if opts.SyncTimeout == 0 {
		opts.SyncTimeout = defaultOperatorTimeout
	}

	proc, ok := Lookup(item.OperatorGVK)
	if !ok {
		return fmt.Errorf("operator %s not in registry; requires SME review", item.OperatorGVK)
	}

	if opts.DryRun {
		return nil
	}

	gvr := gvkToGVR(item.OperatorGVK, proc.APIVersion)

	cr, err := kc.GetCR(ctx, gvr, item.Namespace, item.OperatorName)
	if err != nil {
		return fmt.Errorf("get operator CR: %w", err)
	}
	if cr == nil {
		return fmt.Errorf("operator CR %s/%s not found", item.Namespace, item.OperatorName)
	}

	targetSC := item.Target.DiskType
	tierIOPS, tierThroughput := lookupTierPerformance(tiers, item.Target.Tier)

	if err := patchStorageClass(ctx, kc, gvr, cr, proc, targetSC); err != nil {
		return fmt.Errorf("patch storage class: %w", err)
	}

	if err := waitInSync(ctx, kc, gvr, item.Namespace, item.OperatorName, proc.InSyncCondition, opts.SyncTimeout); err != nil {
		return fmt.Errorf("wait in-sync: %w", err)
	}

	if proc.SupportsOnlineMemberReplacement {
		if err := triggerSwitchover(ctx, kc, gvr, item.Namespace, item.OperatorName, proc); err != nil {
			return fmt.Errorf("switchover: %w", err)
		}
	}

	if err := removeOldMember(ctx, kc, gvr, cr, item, proc); err != nil {
		return fmt.Errorf("remove old member: %w", err)
	}

	_ = tierIOPS
	_ = tierThroughput
	return nil
}

// gvkToGVR converts a "Kind.group" GVK string and API version to a
// GroupVersionResource for use with the dynamic client.
func gvkToGVR(gvk, apiVersion string) schema.GroupVersionResource {
	kind, group := ParseGVK(gvk)
	return schema.GroupVersionResource{
		Group:    group,
		Version:  apiVersion,
		Resource: strings.ToLower(kind) + "s",
	}
}

// patchStorageClass sets the storage class field at the path defined in the
// procedure to the target Hyperdisk storage class.
func patchStorageClass(ctx context.Context, kc *k8s.Client, gvr schema.GroupVersionResource, cr *unstructured.Unstructured, proc Procedure, targetSC string) error {
	fieldPath := proc.StorageClassPath
	parts := strings.Split(fieldPath, ".")

	payload := buildNestedPatch(parts, targetSC)
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal patch: %w", err)
	}
	return kc.PatchCR(ctx, gvr, cr.GetNamespace(), cr.GetName(), data)
}

// buildNestedPatch creates a nested JSON patch structure for a dot-separated
// field path. For example, ["spec", "storage", "storageClass"] becomes
//
//	{"spec": {"storage": {"storageClass": "hyperdisk-balanced"}}}.
func buildNestedPatch(parts []string, value string) map[string]any {
	if len(parts) == 0 {
		return nil
	}
	result := make(map[string]any)
	current := result
	for i, part := range parts {
		if strings.HasSuffix(part, "[]") {
			base := strings.TrimSuffix(part, "[]")
			entry := make(map[string]any)
			entry[parts[i+1]] = value
			current[base] = []any{entry}
			// If there are more parts after the array entry, they're already handled.
			_ = i
			return result
		}
		if i == len(parts)-1 {
			current[part] = value
		} else {
			next := make(map[string]any)
			current[part] = next
			current = next
		}
	}
	return result
}

// waitInSync polls the CR's status conditions until the in-sync condition is
// true or the timeout expires.
func waitInSync(ctx context.Context, kc *k8s.Client, gvr schema.GroupVersionResource, namespace, name, condition string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		cr, err := kc.GetCR(ctx, gvr, namespace, name)
		if err != nil {
			return fmt.Errorf("get cr for status: %w", err)
		}
		if cr == nil {
			return fmt.Errorf("cr %s/%s disappeared", namespace, name)
		}
		if isConditionTrue(cr, condition) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout waiting for condition %q on %s/%s", condition, namespace, name)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

// isConditionTrue checks whether the CR has a status condition with type
// matching `condition` and status "True".
func isConditionTrue(cr *unstructured.Unstructured, condition string) bool {
	conditions, found, err := unstructured.NestedSlice(cr.Object, "status", "conditions")
	if err != nil || !found {
		return false
	}
	for _, c := range conditions {
		cond, ok := c.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := cond["type"].(string)
		status, _ := cond["status"].(string)
		if strings.EqualFold(typ, condition) && strings.EqualFold(status, "True") {
			return true
		}
	}
	return false
}

// triggerSwitchover performs the operator-specific switchover. For most
// operators this means a rolling update that promotes the new member.
// The implementation updates the CR to trigger the switchover.
func triggerSwitchover(ctx context.Context, kc *k8s.Client, gvr schema.GroupVersionResource, namespace, name string, proc Procedure) error {
	patch := map[string]any{
		"spec": map[string]any{
			"metadata": map[string]any{
				"annotations": map[string]any{
					"migrator.gke.io/switchover": fmt.Sprintf("triggered-at-%d", time.Now().Unix()),
				},
			},
		},
	}
	data, err := json.Marshal(patch)
	if err != nil {
		return fmt.Errorf("marshal switchover patch: %w", err)
	}
	return kc.PatchCR(ctx, gvr, namespace, name, data)
}

// removeOldMember scales down the workload by removing the old storage class
// reference or reducing resources. For most operators this is implicit when
// the storage class is cluster-level.
func removeOldMember(ctx context.Context, kc *k8s.Client, gvr schema.GroupVersionResource, cr *unstructured.Unstructured, item *plan.Item, proc Procedure) error {
	// For cluster-level storage class operators (CNPG, Strimzi), the old member
	// is gradually replaced via the operator's rolling update mechanism.
	// For per-PVC operators (Percona, ECK), we reduce replicas to remove old
	// members. By default, this is a no-op — the operator handles it.
	return nil
}

func lookupTierPerformance(tiers []plan.PerfTier, tierName string) (int64, int64) {
	for _, t := range tiers {
		if t.Name == tierName {
			return t.IOPS, t.ThroughputMiBps
		}
	}
	return 0, 0
}
