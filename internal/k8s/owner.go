// SPDX-License-Identifier: Apache-2.0
package k8s

import (
	"context"
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// builtinGroups are the API groups whose owners are ordinary workload
// controllers, not database operators.
var builtinGroups = map[string]bool{
	"":      true, // core
	"apps":  true,
	"batch": true,
}

// RootOwner traces the ownerReferences chain from a starting object up to its
// controlling root. If the chain reaches a Custom Resource (a kind in a
// non-builtin API group), that GVK and name are returned as the operator root.
// Returns empty gvk when the root is an ordinary workload (no operator).
//
// startGVR/startName identify where to begin (e.g. the StatefulSet). Tracing
// uses the dynamic client so any CRD can be followed without compiled types.
func (c *Client) RootOwner(ctx context.Context, namespace string, ownerRefs []metav1.OwnerReference) (gvk string, name string, err error) {
	refs := ownerRefs
	for depth := 0; depth < 10; depth++ {
		ctrl := controllerRef(refs)
		if ctrl == nil {
			return "", "", nil
		}
		gv, perr := schema.ParseGroupVersion(ctrl.APIVersion)
		if perr != nil {
			return "", "", fmt.Errorf("parse ownerRef apiVersion %q: %w", ctrl.APIVersion, perr)
		}
		// A non-builtin group means we've reached a Custom Resource: stop.
		if !builtinGroups[gv.Group] {
			return ctrl.Kind + "." + gv.Group, ctrl.Name, nil
		}
		// Otherwise follow the chain up one more level via the dynamic client.
		next, refErr := c.parentRefs(ctx, namespace, gv, ctrl.Kind, ctrl.Name)
		if refErr != nil {
			// Can't resolve further (RBAC, deleted): treat current as root,
			// which for builtin groups means no operator.
			return "", "", nil //nolint:nilerr // best-effort: unresolved parent ref means no operator root
		}
		if len(next) == 0 {
			return "", "", nil
		}
		refs = next
	}
	return "", "", nil
}

func controllerRef(refs []metav1.OwnerReference) *metav1.OwnerReference {
	for i := range refs {
		if refs[i].Controller != nil && *refs[i].Controller {
			return &refs[i]
		}
	}
	if len(refs) > 0 {
		return &refs[0]
	}
	return nil
}

func (c *Client) parentRefs(ctx context.Context, namespace string, gv schema.GroupVersion, kind, name string) ([]metav1.OwnerReference, error) {
	gvr := schema.GroupVersionResource{
		Group:    gv.Group,
		Version:  gv.Version,
		Resource: strings.ToLower(kind) + "s",
	}
	obj, err := c.Dynamic.Resource(gvr).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return obj.GetOwnerReferences(), nil
}
