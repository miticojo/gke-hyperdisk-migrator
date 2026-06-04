// SPDX-License-Identifier: Apache-2.0
package k8s

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

// RepointDeploymentPVC patches a Deployment so the named pod-template volume
// points at a new PVC claim and the pod targets the given GKE node pool. This
// is the cutover step of Copy-Migrate (docs/design.md §6 step 6).
func (c *Client) RepointDeploymentPVC(ctx context.Context, namespace, deploy, volumeName, newClaim, nodePool string) error {
	d, err := c.GetDeployment(ctx, namespace, deploy)
	if err != nil {
		return err
	}
	volIdx := -1
	for i, v := range d.Spec.Template.Spec.Volumes {
		if v.Name == volumeName && v.PersistentVolumeClaim != nil {
			volIdx = i
			break
		}
	}
	if volIdx < 0 {
		return fmt.Errorf("deployment %s/%s has no PVC volume %q", namespace, deploy, volumeName)
	}

	// nodePool == "" means "restore default scheduling": clear the gke-nodepool
	// selector entirely rather than writing an empty value (which would make the
	// pod unschedulable). A non-empty pool pins the pod to that pool.
	var nodeSelector any
	if nodePool != "" {
		nodeSelector = map[string]any{"cloud.google.com/gke-nodepool": nodePool}
	} else {
		nodeSelector = nil
	}
	patch := map[string]any{
		"spec": map[string]any{
			"template": map[string]any{
				"spec": map[string]any{
					"nodeSelector": nodeSelector,
					"volumes": []any{
						map[string]any{
							"name":                  volumeName,
							"persistentVolumeClaim": map[string]any{"claimName": newClaim},
						},
					},
				},
			},
		},
	}
	data, err := json.Marshal(patch)
	if err != nil {
		return fmt.Errorf("marshal cutover patch: %w", err)
	}
	return c.PatchDeployment(ctx, namespace, deploy, types.StrategicMergePatchType, data)
}

// FindPVCVolumeName returns the pod-template volume name backing a PVC in a
// Deployment, needed to target the right volume during cutover.
func (c *Client) FindPVCVolumeName(ctx context.Context, namespace, deploy, claimName string) (string, error) {
	d, err := c.GetDeployment(ctx, namespace, deploy)
	if err != nil {
		return "", err
	}
	for _, v := range d.Spec.Template.Spec.Volumes {
		if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == claimName {
			return v.Name, nil
		}
	}
	return "", fmt.Errorf("deployment %s/%s has no volume for claim %q", namespace, deploy, claimName)
}

// WaitNoPodsForPVC blocks until no pods in the namespace mount the PVC, i.e. the
// volume can detach (docs/design.md §6 step 2; validation-report §7.2).
func (c *Client) WaitNoPodsForPVC(ctx context.Context, namespace, pvc string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		pods, err := c.ListPodsForPVC(ctx, namespace, pvc)
		if err != nil {
			return err
		}
		if len(pods) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout waiting for pods on pvc %s/%s to terminate (still %d)", namespace, pvc, len(pods))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

// WaitDeploymentRunningOnPool blocks until at least one pod of the deployment is
// Running on the target node pool (docs/design.md §6 step 7).
func (c *Client) WaitDeploymentRunningOnPool(ctx context.Context, namespace, deploy, claim, nodePool string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		pods, err := c.ListPodsForPVC(ctx, namespace, claim)
		if err != nil {
			return err
		}
		for _, p := range pods {
			if p.Status.Phase != corev1.PodRunning || p.Spec.NodeName == "" {
				continue
			}
			pool, _, err := c.GetNodePool(ctx, p.Spec.NodeName)
			if err == nil && pool == nodePool {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout waiting for %s/%s running on pool %s", namespace, deploy, nodePool)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

// HasSuccessfulAttach reports whether any pod for the claim recorded a
// SuccessfulAttachVolume event (docs/design.md §3.4 verify).
func (c *Client) HasSuccessfulAttach(ctx context.Context, namespace, claim string) (bool, error) {
	pods, err := c.ListPodsForPVC(ctx, namespace, claim)
	if err != nil {
		return false, err
	}
	for _, p := range pods {
		evs, err := c.PodEvents(ctx, namespace, p.Name)
		if err != nil {
			return false, err
		}
		for _, e := range evs {
			if e.Reason == "SuccessfulAttachVolume" {
				return true, nil
			}
		}
	}
	return false, nil
}

// DeletePVC deletes a PVC (idempotent).
func (c *Client) DeletePVC(ctx context.Context, namespace, name string) error {
	err := c.Typed.CoreV1().PersistentVolumeClaims(namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete pvc %s/%s: %w", namespace, name, err)
	}
	return nil
}

// WaitPVCGone blocks until the PVC with the given name no longer exists in the
// namespace. Required after DeletePVC for StatefulSet cutover: the
// pvc-protection finalizer keeps the object in Terminating state briefly, and
// CreatePVC (idempotent) would silently no-op on the still-present object,
// leaving the old PVC instead of the new static one.
func (c *Client) WaitPVCGone(ctx context.Context, namespace, name string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		_, err := c.GetPVC(ctx, namespace, name)
		if apierrors.IsNotFound(err) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout waiting for pvc %s/%s to be fully deleted", namespace, name)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// PatchStatefulSetNodeSelector patches a StatefulSet's pod-template nodeSelector
// to pin scheduling to the given GKE node pool. Used during cutover so the STS
// pod restarts on the target N4 pool after the PVC swap.
func (c *Client) PatchStatefulSetNodeSelector(ctx context.Context, namespace, name, nodePool string) error {
	patch := []byte(`{"spec":{"template":{"spec":{"nodeSelector":{"cloud.google.com/gke-nodepool":"` + nodePool + `"}}}}}`)
	_, err := c.Typed.AppsV1().StatefulSets(namespace).Patch(ctx, name, types.StrategicMergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("patch statefulset %s/%s nodeSelector: %w", namespace, name, err)
	}
	return nil
}

// SetFluxSuspend sets spec.suspend on a Flux Kustomization. This is the
// documented, reconciler-honored pause: suspend=true stops Flux reconciling the
// workload during migration; suspend=false resumes it (docs/design.md §9.3).
func (c *Client) SetFluxSuspend(ctx context.Context, namespace, name string, suspend bool) error {
	gvr := schema.GroupVersionResource{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}
	patch := []byte(fmt.Sprintf(`{"spec":{"suspend":%t}}`, suspend))
	_, err := c.Dynamic.Resource(gvr).Namespace(namespace).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("set flux suspend=%t on %s/%s: %w", suspend, namespace, name, err)
	}
	return nil
}

// SetConfigSyncManaged flips the Config Sync object-level management annotation
// (configmanagement.gke.io/managed) on a Deployment. Setting it to "disabled"
// makes Config Sync stop reconciling the object so the migrator's imperative
// cutover is not reverted (docs/design.md §9.3). Passing managed="" removes the
// annotation, handing the object back to Config Sync.
func (c *Client) SetConfigSyncManaged(ctx context.Context, namespace, deploy, managed string) error {
	var ann string
	if managed == "" {
		ann = `{"metadata":{"annotations":{"configmanagement.gke.io/managed":null}}}`
	} else {
		ann = fmt.Sprintf(`{"metadata":{"annotations":{"configmanagement.gke.io/managed":%q}}}`, managed)
	}
	_, err := c.Typed.AppsV1().Deployments(namespace).Patch(ctx, deploy, types.StrategicMergePatchType, []byte(ann), metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("set configsync managed=%q on %s/%s: %w", managed, namespace, deploy, err)
	}
	return nil
}

// RetainPV patches a PersistentVolume's reclaim policy to Retain so deleting its
// bound PVC does not delete the backing Compute disk. Used before deleting a
// StatefulSet-managed source PVC to preserve the non-destructive guarantee.
func (c *Client) RetainPV(ctx context.Context, name string) error {
	if name == "" {
		return nil
	}
	patch := []byte(`{"spec":{"persistentVolumeReclaimPolicy":"Retain"}}`)
	_, err := c.Typed.CoreV1().PersistentVolumes().Patch(ctx, name, types.StrategicMergePatchType, patch, metav1.PatchOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("retain pv %s: %w", name, err)
	}
	return nil
}

// DeletePV deletes a PV (idempotent).
func (c *Client) DeletePV(ctx context.Context, name string) error {
	err := c.Typed.CoreV1().PersistentVolumes().Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete pv %s: %w", name, err)
	}
	return nil
}
