// SPDX-License-Identifier: Apache-2.0
// Package classify implements the per-volume strategy decision tree from
// docs/design.md §2.1 and architecture-diagrams.md §1. It is pure logic over an
// inventory.Volume: no cloud calls, fully unit-testable.
package classify

import (
	"github.com/miticojo/gke-hyperdisk-migrator/internal/inventory"
)

// Strategy is the migration strategy assigned to a volume.
type Strategy string

const (
	// CopyMigrate is the non-destructive default: snapshot → new Hyperdisk →
	// new PV/PVC → cutover. Applies to zonal and regional disks.
	CopyMigrate Strategy = "copy-migrate"
	// Convert is the opt-in destructive in-place fast path, zonal only.
	Convert Strategy = "convert"
	// OperatorManaged delegates to the DB operator via rolling member
	// replacement; never touches the PVC directly.
	OperatorManaged Strategy = "operator-managed"
	// NoOp means the disk is already Hyperdisk; at most a node-pool move/tune.
	NoOp Strategy = "noop"
	// Stop means the volume must not be migrated automatically and needs
	// human (SME) review.
	Stop Strategy = "stop"
)

// Decision is the classification result for one volume.
type Decision struct {
	Strategy Strategy
	// TargetDiskType is the Hyperdisk type to migrate toward, when applicable.
	TargetDiskType string
	// Reason is a short human-readable justification, surfaced in the plan and
	// in stop/manual-review messages.
	Reason string
	// RequiresReview is true for Stop decisions that must block automation.
	RequiresReview bool
}

// Options influences the decision, mirroring user-facing flags.
type Options struct {
	// PreferConvert opts into the in-place convert fast path for zonal disks
	// (--strategy=convert). Ignored for non-zonal or operator-managed volumes.
	PreferConvert bool
}

const (
	hyperdiskBalanced   = "hyperdisk-balanced"
	hyperdiskBalancedHA = "hyperdisk-balanced-high-availability"
)

// Classify assigns a strategy to a single volume following the §1 decision tree:
//
//	operator-managed? → known operator? → operator-managed | STOP (SME)
//	already hyperdisk? → NoOp
//	access mode / constraints (RWX, multi-attach)? → STOP (manual review)
//	regional? → Copy-Migrate to HDBHA
//	zonal + --strategy=convert? → Convert (in place)
//	zonal (default)? → Copy-Migrate to hyperdisk-balanced
func Classify(v inventory.Volume, opts Options) Decision {
	// 1. Operator-managed takes precedence: never do disk surgery here.
	if v.Operator != nil {
		if v.Operator.Known {
			return Decision{
				Strategy: OperatorManaged,
				Reason:   "managed by known operator " + v.Operator.GVK + "; rolling member replacement via CR",
			}
		}
		return Decision{
			Strategy:       Stop,
			Reason:         "operator-managed by unknown CRD " + v.Operator.GVK + "; requires SME review",
			RequiresReview: true,
		}
	}

	// 2. Already Hyperdisk: no storage migration.
	if v.Source.AlreadyHyperdisk {
		return Decision{
			Strategy: NoOp,
			Reason:   "disk is already Hyperdisk; only node-pool move / re-tune may apply",
		}
	}

	// 3. Access-mode / multi-attach constraints: never blindly migrated.
	if v.AccessMode == inventory.AccessRWX || v.AccessMode == inventory.AccessROX {
		return Decision{
			Strategy:       Stop,
			Reason:         "access mode " + string(v.AccessMode) + " (multi-attach) is not supported for automated migration; manual review",
			RequiresReview: true,
		}
	}

	// 4. Regional: convert is unsupported by gcloud; only Copy-Migrate to HDBHA.
	if v.Source.Scope == inventory.ScopeRegional {
		return Decision{
			Strategy:       CopyMigrate,
			TargetDiskType: hyperdiskBalancedHA,
			Reason:         "regional disk: snapshot → restore to hyperdisk-balanced-high-availability (convert not supported for regional)",
		}
	}

	// 5. Zonal: convert opt-in fast path, else Copy-Migrate.
	if opts.PreferConvert {
		return Decision{
			Strategy:       Convert,
			TargetDiskType: hyperdiskBalanced,
			Reason:         "zonal disk with --strategy=convert: in-place conversion (permanent, snapshot still mandatory)",
		}
	}
	return Decision{
		Strategy:       CopyMigrate,
		TargetDiskType: hyperdiskBalanced,
		Reason:         "zonal disk (default): snapshot → new hyperdisk-balanced → new PV/PVC",
	}
}
