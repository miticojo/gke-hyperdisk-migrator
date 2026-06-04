// SPDX-License-Identifier: Apache-2.0
// Package gcp wraps the Compute Engine and Cloud Monitoring APIs used by the
// migrator. The Compute layer is always driven directly, never through Git,
// because disks/snapshots are not Kubernetes objects (docs/design.md §9.1).
package gcp

import (
	"context"
	"fmt"
	"os/exec"
	"strings"

	compute "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
)

// DiskInfo is the subset of Compute disk state the migrator reasons about.
type DiskInfo struct {
	Name                  string
	Type                  string // short type, e.g. pd-balanced, hyperdisk-balanced
	Status                string
	SizeGb                int64
	Zone                  string
	Region                string
	ReplicaZones          []string
	Users                 []string
	ProvisionedIops       int64
	ProvisionedThroughput int64
	Regional              bool
}

// Detached reports whether the disk has no attached users.
func (d DiskInfo) Detached() bool { return len(d.Users) == 0 }

// AlreadyHyperdisk reports whether the disk is any hyperdisk-* type.
func (d DiskInfo) AlreadyHyperdisk() bool { return strings.HasPrefix(d.Type, "hyperdisk-") }

// Compute is the Compute Engine client used by assess/execute/rollback/cleanup.
type Compute struct {
	project   string
	disks     *compute.DisksClient
	regDisks  *compute.RegionDisksClient
	snapshots *compute.SnapshotsClient
}

// retryCall wraps fn with exponential backoff for transient GCP errors.
func (c *Compute) retryCall(ctx context.Context, fn func(context.Context) error) error {
	return retry(ctx, fn)
}

// NewCompute builds a Compute client for a project.
func NewCompute(ctx context.Context, project string) (*Compute, error) {
	opts := clientOptions()
	disks, err := compute.NewDisksRESTClient(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("disks client: %w", err)
	}
	regDisks, err := compute.NewRegionDisksRESTClient(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("region disks client: %w", err)
	}
	snaps, err := compute.NewSnapshotsRESTClient(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("snapshots client: %w", err)
	}
	return &Compute{project: project, disks: disks, regDisks: regDisks, snapshots: snaps}, nil
}

// Close releases the underlying clients.
func (c *Compute) Close() error {
	var errs []string
	for _, cl := range []interface{ Close() error }{c.disks, c.regDisks, c.snapshots} {
		if cl != nil {
			if err := cl.Close(); err != nil {
				errs = append(errs, err.Error())
			}
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("close: %s", strings.Join(errs, "; "))
	}
	return nil
}

func shortType(url string) string {
	// type URLs look like .../diskTypes/pd-balanced
	if i := strings.LastIndex(url, "/"); i >= 0 {
		return url[i+1:]
	}
	return url
}

func lastSeg(url string) string { return shortType(url) }

// GetZonalDisk fetches a zonal disk (with retry for transient errors).
func (c *Compute) GetZonalDisk(ctx context.Context, zone, name string) (DiskInfo, error) {
	var di DiskInfo
	err := c.retryCall(ctx, func(ctx context.Context) error {
		d, err := c.disks.Get(ctx, &computepb.GetDiskRequest{Project: c.project, Zone: zone, Disk: name})
		if err != nil {
			return fmt.Errorf("get zonal disk %s/%s: %w", zone, name, err)
		}
		di = diskInfoFromPB(d, false)
		return nil
	})
	return di, err
}

// GetRegionalDisk fetches a regional disk (with retry for transient errors).
func (c *Compute) GetRegionalDisk(ctx context.Context, region, name string) (DiskInfo, error) {
	var di DiskInfo
	err := c.retryCall(ctx, func(ctx context.Context) error {
		d, err := c.regDisks.Get(ctx, &computepb.GetRegionDiskRequest{Project: c.project, Region: region, Disk: name})
		if err != nil {
			return fmt.Errorf("get regional disk %s/%s: %w", region, name, err)
		}
		di = diskInfoFromPB(d, true)
		return nil
	})
	return di, err
}

func diskInfoFromPB(d *computepb.Disk, regional bool) DiskInfo {
	info := DiskInfo{
		Name:                  d.GetName(),
		Type:                  shortType(d.GetType()),
		Status:                d.GetStatus(),
		SizeGb:                d.GetSizeGb(),
		Users:                 d.GetUsers(),
		ProvisionedIops:       d.GetProvisionedIops(),
		ProvisionedThroughput: d.GetProvisionedThroughput(),
		Regional:              regional,
	}
	if regional {
		info.Region = lastSeg(d.GetRegion())
		for _, z := range d.GetReplicaZones() {
			info.ReplicaZones = append(info.ReplicaZones, lastSeg(z))
		}
	} else {
		info.Zone = lastSeg(d.GetZone())
	}
	return info
}

// SnapshotZonalDisk creates a snapshot of a zonal disk and waits for completion.
func (c *Compute) SnapshotZonalDisk(ctx context.Context, zone, disk, snapshotName string) error {
	return c.retryCall(ctx, func(ctx context.Context) error {
		op, err := c.disks.CreateSnapshot(ctx, &computepb.CreateSnapshotDiskRequest{
			Project: c.project, Zone: zone, Disk: disk,
			SnapshotResource: &computepb.Snapshot{Name: proto.String(snapshotName)},
		})
		if err != nil {
			return fmt.Errorf("create snapshot %s: %w", snapshotName, err)
		}
		if err := op.Wait(ctx); err != nil {
			return fmt.Errorf("wait snapshot %s: %w", snapshotName, err)
		}
		return nil
	})
}

// SnapshotRegionalDisk creates a snapshot of a regional disk and waits.
func (c *Compute) SnapshotRegionalDisk(ctx context.Context, region, disk, snapshotName string) error {
	return c.retryCall(ctx, func(ctx context.Context) error {
		op, err := c.regDisks.CreateSnapshot(ctx, &computepb.CreateSnapshotRegionDiskRequest{
			Project: c.project, Region: region, Disk: disk,
			SnapshotResource: &computepb.Snapshot{Name: proto.String(snapshotName)},
		})
		if err != nil {
			return fmt.Errorf("create regional snapshot %s: %w", snapshotName, err)
		}
		if err := op.Wait(ctx); err != nil {
			return fmt.Errorf("wait regional snapshot %s: %w", snapshotName, err)
		}
		return nil
	})
}

// SnapshotExists reports whether a snapshot with the given name already exists
// (idempotency: a re-run must not create a second snapshot).
func (c *Compute) SnapshotExists(ctx context.Context, name string) (bool, error) {
	var exists bool
	err := c.retryCall(ctx, func(ctx context.Context) error {
		_, err := c.snapshots.Get(ctx, &computepb.GetSnapshotRequest{Project: c.project, Snapshot: name})
		if err != nil {
			if isNotFound(err) {
				exists = false
				return nil
			}
			return fmt.Errorf("get snapshot %s: %w", name, err)
		}
		exists = true
		return nil
	})
	return exists, err
}

// ZonalDiskSpec describes a new zonal Hyperdisk to create from a snapshot.
type ZonalDiskSpec struct {
	Name                  string
	Zone                  string
	Type                  string // hyperdisk-balanced
	SizeGb                int64
	SourceSnapshot        string
	ProvisionedIops       int64
	ProvisionedThroughput int64
}

// CreateZonalHyperdiskFromSnapshot creates a new zonal Hyperdisk and waits.
func (c *Compute) CreateZonalHyperdiskFromSnapshot(ctx context.Context, s ZonalDiskSpec) error {
	return c.retryCall(ctx, func(ctx context.Context) error {
		disk := &computepb.Disk{
			Name:           proto.String(s.Name),
			SizeGb:         proto.Int64(s.SizeGb),
			Type:           proto.String(fmt.Sprintf("projects/%s/zones/%s/diskTypes/%s", c.project, s.Zone, s.Type)),
			SourceSnapshot: proto.String(fmt.Sprintf("projects/%s/global/snapshots/%s", c.project, s.SourceSnapshot)),
		}
		if s.ProvisionedIops > 0 {
			disk.ProvisionedIops = proto.Int64(s.ProvisionedIops)
		}
		if s.ProvisionedThroughput > 0 {
			disk.ProvisionedThroughput = proto.Int64(s.ProvisionedThroughput)
		}
		op, err := c.disks.Insert(ctx, &computepb.InsertDiskRequest{Project: c.project, Zone: s.Zone, DiskResource: disk})
		if err != nil {
			return fmt.Errorf("create zonal hyperdisk %s: %w", s.Name, err)
		}
		if err := op.Wait(ctx); err != nil {
			return fmt.Errorf("wait zonal hyperdisk %s: %w", s.Name, err)
		}
		return nil
	})
}

// RegionalDiskSpec describes a new regional Hyperdisk Balanced HA disk.
type RegionalDiskSpec struct {
	Name                  string
	Region                string
	ReplicaZones          []string
	SizeGb                int64
	SourceSnapshot        string
	ProvisionedIops       int64
	ProvisionedThroughput int64
}

// CreateRegionalHDBHAFromSnapshot creates a regional HDBHA disk and waits.
func (c *Compute) CreateRegionalHDBHAFromSnapshot(ctx context.Context, s RegionalDiskSpec) error {
	return c.retryCall(ctx, func(ctx context.Context) error {
		zones := make([]string, 0, len(s.ReplicaZones))
		for _, z := range s.ReplicaZones {
			zones = append(zones, fmt.Sprintf("projects/%s/zones/%s", c.project, z))
		}
		disk := &computepb.Disk{
			Name:           proto.String(s.Name),
			SizeGb:         proto.Int64(s.SizeGb),
			Type:           proto.String(fmt.Sprintf("projects/%s/regions/%s/diskTypes/hyperdisk-balanced-high-availability", c.project, s.Region)),
			SourceSnapshot: proto.String(fmt.Sprintf("projects/%s/global/snapshots/%s", c.project, s.SourceSnapshot)),
			ReplicaZones:   zones,
		}
		if s.ProvisionedIops > 0 {
			disk.ProvisionedIops = proto.Int64(s.ProvisionedIops)
		}
		if s.ProvisionedThroughput > 0 {
			disk.ProvisionedThroughput = proto.Int64(s.ProvisionedThroughput)
		}
		op, err := c.regDisks.Insert(ctx, &computepb.InsertRegionDiskRequest{Project: c.project, Region: s.Region, DiskResource: disk})
		if err != nil {
			return fmt.Errorf("create regional hdbha %s: %w", s.Name, err)
		}
		if err := op.Wait(ctx); err != nil {
			return fmt.Errorf("wait regional hdbha %s: %w", s.Name, err)
		}
		return nil
	})
}

// DiskExistsZonal reports whether a zonal disk already exists (idempotency).
func (c *Compute) DiskExistsZonal(ctx context.Context, zone, name string) (bool, error) {
	di, err := c.GetZonalDisk(ctx, zone, name)
	if err != nil {
		if isNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return di.Name != "", nil
}

// DiskExistsRegional reports whether a regional disk already exists.
func (c *Compute) DiskExistsRegional(ctx context.Context, region, name string) (bool, error) {
	di, err := c.GetRegionalDisk(ctx, region, name)
	if err != nil {
		if isNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return di.Name != "", nil
}

// CreateZonalDiskFromSnapshot creates a zonal disk from a snapshot with the
// given type and waits for completion. Used by rollback to restore the original
// PD type after a failed in-place conversion.
func (c *Compute) CreateZonalDiskFromSnapshot(ctx context.Context, zone, name, diskType, snapshotName string, sizeGb int64, iops, throughput int64) error {
	return c.retryCall(ctx, func(ctx context.Context) error {
		disk := &computepb.Disk{
			Name:           proto.String(name),
			SizeGb:         proto.Int64(sizeGb),
			Type:           proto.String(fmt.Sprintf("projects/%s/zones/%s/diskTypes/%s", c.project, zone, diskType)),
			SourceSnapshot: proto.String(fmt.Sprintf("projects/%s/global/snapshots/%s", c.project, snapshotName)),
		}
		if iops > 0 {
			disk.ProvisionedIops = proto.Int64(iops)
		}
		if throughput > 0 {
			disk.ProvisionedThroughput = proto.Int64(throughput)
		}
		op, err := c.disks.Insert(ctx, &computepb.InsertDiskRequest{Project: c.project, Zone: zone, DiskResource: disk})
		if err != nil {
			return fmt.Errorf("create zonal disk %s from snapshot: %w", name, err)
		}
		return op.Wait(ctx)
	})
}

// DeleteZonalDisk deletes a zonal disk and waits.
func (c *Compute) DeleteZonalDisk(ctx context.Context, zone, name string) error {
	return c.retryCall(ctx, func(ctx context.Context) error {
		op, err := c.disks.Delete(ctx, &computepb.DeleteDiskRequest{Project: c.project, Zone: zone, Disk: name})
		if err != nil {
			if isNotFound(err) {
				return nil
			}
			return fmt.Errorf("delete zonal disk %s: %w", name, err)
		}
		return op.Wait(ctx)
	})
}

// DeleteRegionalDisk deletes a regional disk and waits.
func (c *Compute) DeleteRegionalDisk(ctx context.Context, region, name string) error {
	return c.retryCall(ctx, func(ctx context.Context) error {
		op, err := c.regDisks.Delete(ctx, &computepb.DeleteRegionDiskRequest{Project: c.project, Region: region, Disk: name})
		if err != nil {
			if isNotFound(err) {
				return nil
			}
			return fmt.Errorf("delete regional disk %s: %w", name, err)
		}
		return op.Wait(ctx)
	})
}

// DeleteSnapshot deletes a snapshot and waits.
func (c *Compute) DeleteSnapshot(ctx context.Context, name string) error {
	return c.retryCall(ctx, func(ctx context.Context) error {
		op, err := c.snapshots.Delete(ctx, &computepb.DeleteSnapshotRequest{Project: c.project, Snapshot: name})
		if err != nil {
			if isNotFound(err) {
				return nil
			}
			return fmt.Errorf("delete snapshot %s: %w", name, err)
		}
		return op.Wait(ctx)
	})
}

// ConvertZonalDiskInPlace performs the destructive in-place conversion of a
// zonal disk to a Hyperdisk type (docs/design.md §1, Convert strategy).
//
// Compute Engine exposes no public REST "convert" method; gcloud implements it
// client-side. To stay faithful to the validated procedure
// (docs/validation-report.md §7.4) the migrator shells out to gcloud for this
// opt-in fast path only. The default Copy-Migrate path uses the native API.
func (c *Compute) ConvertZonalDiskInPlace(ctx context.Context, zone, name, targetType string) error {
	return c.retryCall(ctx, func(ctx context.Context) error {
		cmd := exec.CommandContext(ctx, "gcloud", "compute", "disks", "convert", name, // #nosec G204 -- fixed gcloud CLI, positional args, no shell
			"--project="+c.project, "--zone="+zone, "--target-disk-type="+targetType)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("gcloud disks convert %s: %w: %s", name, err, strings.TrimSpace(string(out)))
		}
		return nil
	})
}

func isNotFound(err error) bool {
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "notfound") || strings.Contains(s, "not found") || strings.Contains(s, "404")
}
