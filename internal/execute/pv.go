// SPDX-License-Identifier: Apache-2.0
package execute

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
)

func buildStaticPVPVC(item *plan.Item, tiers []plan.PerfTier, project string) (*corev1.PersistentVolume, *corev1.PersistentVolumeClaim) {
	diskName := targetDiskName(item.PV, item.SourceDisk.Name)
	pvName := diskName + "-pv"
	capacity := resource.MustParse(fmt.Sprintf("%dGi", item.SourceDisk.SizeGi))
	storageClass := item.Target.DiskType
	vacName := "vac-" + item.Target.Tier
	fsType := item.SourceDisk.FSType
	if fsType == "" {
		fsType = "ext4"
	}

	labels := map[string]string{
		"app.kubernetes.io/managed-by": "gke-hyperdisk-migrator",
		"migrator.gke.io/source-pv":    item.PV,
	}

	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name:   pvName,
			Labels: labels,
		},
		Spec: corev1.PersistentVolumeSpec{
			Capacity: corev1.ResourceList{
				corev1.ResourceStorage: capacity,
			},
			AccessModes: []corev1.PersistentVolumeAccessMode{
				corev1.ReadWriteOnce,
			},
			PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimRetain,
			StorageClassName:              storageClass,
			VolumeAttributesClassName:     &vacName,
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{
					Driver:       "pd.csi.storage.gke.io",
					VolumeHandle: diskURI(project, item.SourceDisk.Zone, item.SourceDisk.Region, diskName),
					FSType:       fsType,
				},
			},
			NodeAffinity: buildNodeAffinity(item),
		},
	}

	pvcName := targetPVCName(item.PVC)
	if item.WorkloadKind == "StatefulSet" {
		pvcName = item.PVC
	}

	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pvcName,
			Namespace: item.Namespace,
			Labels:    labels,
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{
				corev1.ReadWriteOnce,
			},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: capacity,
				},
			},
			StorageClassName:          &storageClass,
			VolumeAttributesClassName: &vacName,
			VolumeName:                pvName,
		},
	}

	return pv, pvc
}

// buildNodeAffinity pins the static PV to the zone(s) of its backing disk so the
// scheduler only places the pod where the Hyperdisk can attach
// (docs/validation-report.md §11.8). Zonal → single zone; regional → replica
// zones.
func buildNodeAffinity(item *plan.Item) *corev1.VolumeNodeAffinity {
	var values []string
	switch item.SourceDisk.Scope {
	case "regional":
		values = item.SourceDisk.ReplicaZones
	default:
		if item.SourceDisk.Zone != "" {
			values = []string{item.SourceDisk.Zone}
		}
	}
	if len(values) == 0 {
		return nil
	}
	return &corev1.VolumeNodeAffinity{
		Required: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{
				MatchExpressions: []corev1.NodeSelectorRequirement{{
					Key:      "topology.gke.io/zone",
					Operator: corev1.NodeSelectorOpIn,
					Values:   values,
				}},
			}},
		},
	}
}
