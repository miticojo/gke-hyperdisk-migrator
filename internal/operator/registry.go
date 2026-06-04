// SPDX-License-Identifier: Apache-2.0
// Package operator holds the registry of known database operators and the rules
// for detecting and migrating operator-managed workloads (docs/design.md §2.3).
// Unknown operators must be stopped for SME review — never disk-surgered.
package operator

import "strings"

// Procedure describes how to migrate a workload managed by a known operator:
// which CR field carries the storage class, which status condition signals
// that a freshly added member has finished syncing, and the CR API version.
type Procedure struct {
	// GVK is the kind.group of the root Custom Resource, e.g.
	// "Cluster.postgresql.cnpg.io".
	GVK string
	// DisplayName is a human label for messages.
	DisplayName string
	// APIVersion is the CR API version (e.g. "v1").
	APIVersion string
	// StorageClassPath is the CR field (dot path) holding the storage class.
	StorageClassPath string
	// InSyncCondition is the operator status condition to observe for "in sync".
	InSyncCondition string
	// SupportsOnlineMemberReplacement is false when only backup/restore to a
	// new cluster is possible (fallback path).
	SupportsOnlineMemberReplacement bool
}

// registry maps a normalized GVK to its migration procedure.
var registry = map[string]Procedure{
	"cluster.postgresql.cnpg.io": {
		GVK:                             "Cluster.postgresql.cnpg.io",
		DisplayName:                     "CloudNativePG",
		APIVersion:                      "v1",
		StorageClassPath:                "spec.storage.storageClass",
		InSyncCondition:                 "Ready",
		SupportsOnlineMemberReplacement: true,
	},
	"perconaxtradbcluster.pxc.percona.com": {
		GVK:                             "PerconaXtraDBCluster.pxc.percona.com",
		DisplayName:                     "Percona XtraDB",
		APIVersion:                      "v1",
		StorageClassPath:                "spec.pxc.volumeSpec.persistentVolumeClaim.storageClassName",
		InSyncCondition:                 "ready",
		SupportsOnlineMemberReplacement: true,
	},
	"kafka.kafka.strimzi.io": {
		GVK:                             "Kafka.kafka.strimzi.io",
		DisplayName:                     "Strimzi Kafka",
		APIVersion:                      "v1beta2",
		StorageClassPath:                "spec.kafka.storage.class",
		InSyncCondition:                 "Ready",
		SupportsOnlineMemberReplacement: true,
	},
	"elasticsearch.elasticsearch.k8s.elastic.co": {
		GVK:                             "Elasticsearch.elasticsearch.k8s.elastic.co",
		DisplayName:                     "Elastic Cloud on Kubernetes",
		APIVersion:                      "v1",
		StorageClassPath:                "spec.nodeSets[].volumeClaimTemplates",
		InSyncCondition:                 "Ready",
		SupportsOnlineMemberReplacement: true,
	},
}

// Lookup returns the procedure for a GVK and whether it is known. GVK matching
// is case-insensitive and tolerant of "Kind.group" or "kind.group" forms.
func Lookup(gvk string) (Procedure, bool) {
	p, ok := registry[strings.ToLower(gvk)]
	return p, ok
}

// Known reports whether a GVK is in the registry.
func Known(gvk string) bool {
	_, ok := Lookup(gvk)
	return ok
}

// All returns every registered procedure (for `assess` reporting / docs).
func All() []Procedure {
	out := make([]Procedure, 0, len(registry))
	for _, p := range registry {
		out = append(out, p)
	}
	return out
}

// ParseGVK splits a "Kind.group" string into its components.
func ParseGVK(gvk string) (kind, group string) {
	if i := strings.Index(gvk, "."); i >= 0 {
		return gvk[:i], gvk[i+1:]
	}
	return gvk, ""
}
