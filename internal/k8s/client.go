// SPDX-License-Identifier: Apache-2.0
// Package k8s wraps client-go for the cluster reads `assess` needs and the
// gated mutations `execute`/`rollback` perform. Kubernetes objects are the
// GitOps-owned layer; in GitOps mode these mutations are replaced by commits
// (docs/design.md §9), so they are isolated behind this client.
package k8s

import (
	"context"
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

// Client bundles a typed clientset and a dynamic client (for tracing arbitrary
// CRD owners) against one cluster context.
type Client struct {
	Typed   kubernetes.Interface
	Dynamic dynamic.Interface
}

// NewFromKubeconfig builds a Client from the default kubeconfig loading rules,
// optionally overriding the context.
func NewFromKubeconfig(contextName string) (*Client, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	overrides := &clientcmd.ConfigOverrides{}
	if contextName != "" {
		overrides.CurrentContext = contextName
	}
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("load kubeconfig: %w", err)
	}
	typed, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("typed client: %w", err)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("dynamic client: %w", err)
	}
	return &Client{Typed: typed, Dynamic: dyn}, nil
}

// ListPVCs returns all PVCs across namespaces (or one namespace if set).
func (c *Client) ListPVCs(ctx context.Context, namespace string) ([]corev1.PersistentVolumeClaim, error) {
	l, err := c.Typed.CoreV1().PersistentVolumeClaims(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list pvcs: %w", err)
	}
	return l.Items, nil
}

// GetPV fetches a PersistentVolume by name.
func (c *Client) GetPV(ctx context.Context, name string) (*corev1.PersistentVolume, error) {
	return c.Typed.CoreV1().PersistentVolumes().Get(ctx, name, metav1.GetOptions{})
}

// GetStorageClass fetches a StorageClass by name.
func (c *Client) GetStorageClass(ctx context.Context, name string) (*storagev1.StorageClass, error) {
	return c.Typed.StorageV1().StorageClasses().Get(ctx, name, metav1.GetOptions{})
}

// ListPodsForPVC returns pods in a namespace that mount the given PVC.
func (c *Client) ListPodsForPVC(ctx context.Context, namespace, pvc string) ([]corev1.Pod, error) {
	pods, err := c.Typed.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list pods: %w", err)
	}
	var out []corev1.Pod
	for _, p := range pods.Items {
		for _, v := range p.Spec.Volumes {
			if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == pvc {
				out = append(out, p)
			}
		}
	}
	return out, nil
}

// GetRootSyncRepo reads the git repository URL from the single Config Sync
// RootSync (config-management-system/root-sync). Used by assess to populate the
// GitOps repo so the suspend/PR flow knows where to commit.
func (c *Client) GetRootSyncRepo(ctx context.Context) (string, error) {
	gvr := schema.GroupVersionResource{Group: "configsync.gke.io", Version: "v1beta1", Resource: "rootsyncs"}
	obj, err := c.Dynamic.Resource(gvr).Namespace("config-management-system").Get(ctx, "root-sync", metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("get rootsync: %w", err)
	}
	repo, _, err := unstructured.NestedString(obj.Object, "spec", "git", "repo")
	if err != nil {
		return "", err
	}
	return repo, nil
}

// GetFluxRepoPath resolves a Flux Kustomization (ns/name) to its Git repository
// URL and sync path: spec.path on the Kustomization, and spec.url on the
// GitRepository referenced by spec.sourceRef. Used by assess to populate the
// GitOps repo/path so the suspend flow knows where to commit.
func (c *Client) GetFluxRepoPath(ctx context.Context, namespace, name string) (repo, path string, err error) {
	ksGVR := schema.GroupVersionResource{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}
	ks, err := c.Dynamic.Resource(ksGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", "", fmt.Errorf("get kustomization %s/%s: %w", namespace, name, err)
	}
	path, _, _ = unstructured.NestedString(ks.Object, "spec", "path")
	path = strings.TrimPrefix(path, "./")
	srcKind, _, _ := unstructured.NestedString(ks.Object, "spec", "sourceRef", "kind")
	srcName, _, _ := unstructured.NestedString(ks.Object, "spec", "sourceRef", "name")
	srcNS, _, _ := unstructured.NestedString(ks.Object, "spec", "sourceRef", "namespace")
	if srcNS == "" {
		srcNS = namespace
	}
	if srcKind == "GitRepository" && srcName != "" {
		grGVR := schema.GroupVersionResource{Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "gitrepositories"}
		gr, gerr := c.Dynamic.Resource(grGVR).Namespace(srcNS).Get(ctx, srcName, metav1.GetOptions{})
		if gerr == nil {
			repo, _, _ = unstructured.NestedString(gr.Object, "spec", "url")
		}
	}
	return repo, path, nil
}

// ListNodeNamesByPool returns the names of all nodes belonging to a GKE node
// pool, used by the nodepool-drain rollout endgame.
func (c *Client) ListNodeNamesByPool(ctx context.Context, pool string) ([]string, error) {
	nodes, err := c.Typed.CoreV1().Nodes().List(ctx, metav1.ListOptions{
		LabelSelector: "cloud.google.com/gke-nodepool=" + pool,
	})
	if err != nil {
		return nil, fmt.Errorf("list nodes for pool %s: %w", pool, err)
	}
	out := make([]string, 0, len(nodes.Items))
	for _, n := range nodes.Items {
		out = append(out, n.Name)
	}
	return out, nil
}

// GetNodePool returns the GKE node pool label of a node.
func (c *Client) GetNodePool(ctx context.Context, nodeName string) (string, string, error) {
	n, err := c.Typed.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return "", "", fmt.Errorf("get node %s: %w", nodeName, err)
	}
	pool := n.Labels["cloud.google.com/gke-nodepool"]
	machine := n.Labels["node.kubernetes.io/instance-type"]
	if machine == "" {
		machine = n.Labels["beta.kubernetes.io/instance-type"]
	}
	return pool, machine, nil
}

// ScaleDeployment sets the replica count of a Deployment. It uses a
// strategic-merge patch on spec.replicas rather than the scale subresource's
// read-then-update so it never fails with an optimistic-concurrency conflict
// when the object was modified by a preceding step (e.g. the cutover patch).
func (c *Client) ScaleDeployment(ctx context.Context, namespace, name string, replicas int32) error {
	patch := []byte(fmt.Sprintf(`{"spec":{"replicas":%d}}`, replicas))
	_, err := c.Typed.AppsV1().Deployments(namespace).Patch(ctx, name, types.StrategicMergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("scale %s/%s to %d: %w", namespace, name, replicas, err)
	}
	return nil
}

// ScaleStatefulSet sets the replica count of a StatefulSet via a
// strategic-merge patch (conflict-free, see ScaleDeployment).
func (c *Client) ScaleStatefulSet(ctx context.Context, namespace, name string, replicas int32) error {
	patch := []byte(fmt.Sprintf(`{"spec":{"replicas":%d}}`, replicas))
	_, err := c.Typed.AppsV1().StatefulSets(namespace).Patch(ctx, name, types.StrategicMergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("scale statefulset %s/%s to %d: %w", namespace, name, replicas, err)
	}
	return nil
}

// GetStatefulSet fetches a StatefulSet.
func (c *Client) GetStatefulSet(ctx context.Context, namespace, name string) (*appsv1.StatefulSet, error) {
	return c.Typed.AppsV1().StatefulSets(namespace).Get(ctx, name, metav1.GetOptions{})
}

// GetDeployment fetches a Deployment.
func (c *Client) GetDeployment(ctx context.Context, namespace, name string) (*appsv1.Deployment, error) {
	return c.Typed.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
}

// PatchDeployment applies a strategic-merge or JSON patch to a Deployment.
func (c *Client) PatchDeployment(ctx context.Context, namespace, name string, pt types.PatchType, data []byte) error {
	_, err := c.Typed.AppsV1().Deployments(namespace).Patch(ctx, name, pt, data, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("patch deployment %s/%s: %w", namespace, name, err)
	}
	return nil
}

// CreatePV creates a static PersistentVolume (idempotent: AlreadyExists is ok).
func (c *Client) CreatePV(ctx context.Context, pv *corev1.PersistentVolume) error {
	_, err := c.Typed.CoreV1().PersistentVolumes().Create(ctx, pv, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create pv %s: %w", pv.Name, err)
	}
	return nil
}

// CreatePVC creates a PersistentVolumeClaim (idempotent).
func (c *Client) CreatePVC(ctx context.Context, pvc *corev1.PersistentVolumeClaim) error {
	_, err := c.Typed.CoreV1().PersistentVolumeClaims(pvc.Namespace).Create(ctx, pvc, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create pvc %s/%s: %w", pvc.Namespace, pvc.Name, err)
	}
	return nil
}

// GetPVC fetches a PVC.
func (c *Client) GetPVC(ctx context.Context, namespace, name string) (*corev1.PersistentVolumeClaim, error) {
	return c.Typed.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, name, metav1.GetOptions{})
}

// PVCExists reports whether a PVC exists.
func (c *Client) PVCExists(ctx context.Context, namespace, name string) (bool, error) {
	_, err := c.GetPVC(ctx, namespace, name)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// GetCR fetches a Custom Resource by GVR, namespace, and name using the
// dynamic client. Returns nil, nil if not found.
func (c *Client) GetCR(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error) {
	obj, err := c.Dynamic.Resource(gvr).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get cr %s/%s: %w", namespace, name, err)
	}
	return obj, nil
}

// PatchCR applies a JSON patch to a Custom Resource.
func (c *Client) PatchCR(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string, data []byte) error {
	_, err := c.Dynamic.Resource(gvr).Namespace(namespace).Patch(ctx, name, types.JSONPatchType, data, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("patch cr %s/%s: %w", namespace, name, err)
	}
	return nil
}

// GVR is a convenience constructor for schema.GroupVersionResource.
func GVR(group, version, resource string) schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: group, Version: version, Resource: resource}
}

// PodEventsForPVC returns recent events referencing a PVC's pods, used by verify
// to confirm SuccessfulAttachVolume.
func (c *Client) PodEvents(ctx context.Context, namespace, podName string) ([]corev1.Event, error) {
	evs, err := c.Typed.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{
		FieldSelector: fmt.Sprintf("involvedObject.name=%s", podName),
	})
	if err != nil {
		return nil, fmt.Errorf("list events for %s: %w", podName, err)
	}
	return evs.Items, nil
}
