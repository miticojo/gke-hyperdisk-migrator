// SPDX-License-Identifier: Apache-2.0
// Package tune adjusts performance of a bound PVC via VolumeAttributesClass
// (docs/design.md §3.5, §5). Changing volumeAttributesClassName on a bound PVC
// triggers ModifyVolume online, with no downtime.
package tune

import (
	"context"
	"fmt"

	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/k8s"
)

// Options configures the tune operation.
type Options struct {
	DryRun bool
}

// Run updates the volumeAttributesClassName on a bound PVC, triggering online
// ModifyVolume to adjust IOPS/throughput without downtime.
func Run(ctx context.Context, kc *k8s.Client, namespace, pvcName, vacName string, opts Options) error {
	if opts.DryRun {
		return nil
	}
	patch := fmt.Sprintf(`[{"op":"replace","path":"/spec/volumeAttributesClassName","value":%q}]`, vacName)
	_, err := kc.Typed.CoreV1().PersistentVolumeClaims(namespace).Patch(ctx, pvcName, types.JSONPatchType, []byte(patch), metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("patch pvc %s/%s volumeAttributesClassName to %q: %w", namespace, pvcName, vacName, err)
	}
	return nil
}

// EnsureVAC creates a VolumeAttributesClass if it does not already exist.
// The VAC defines the IOPS/throughput profile for a performance tier.
func EnsureVAC(ctx context.Context, kc *k8s.Client, name string, iops, throughputMiBps int64, opts Options) error {
	if opts.DryRun {
		return nil
	}
	vac := &storagev1.VolumeAttributesClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "gke-hyperdisk-migrator",
			},
		},
		DriverName: "pd.csi.storage.gke.io",
		Parameters: map[string]string{
			"iops":       fmt.Sprintf("%d", iops),
			"throughput": fmt.Sprintf("%dMi", throughputMiBps),
		},
	}
	_, err := kc.Typed.StorageV1().VolumeAttributesClasses().Create(ctx, vac, metav1.CreateOptions{})
	if err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return fmt.Errorf("create vac %s: %w", name, err)
	}
	return nil
}
