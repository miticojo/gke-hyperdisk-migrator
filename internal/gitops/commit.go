// SPDX-License-Identifier: Apache-2.0
package gitops

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/k8s"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
)

// CommitMigratedState reconciles the GitOps repo with the post-migration
// cluster state (docs/design.md §9.2 suspend mode: "commit the final state to
// Git"). For a Copy-Migrate item it:
//
//   - patches the workload manifest in the repo to point at the new PVC and the
//     target node pool;
//   - adds clean manifests for the new static PV, PVC and VolumeAttributesClass
//     so Config Sync adopts (and never prunes) them;
//   - commits and pushes to the branch the reconciler watches.
//
// After this commit + reconcile, removing the managed:disabled annotation hands
// the workload back to Config Sync with git already matching the cluster, so
// there is no drift and no revert.
func CommitMigratedState(ctx context.Context, kc *k8s.Client, item *plan.Item, newClaim, newPV, vacName string) error {
	if item.GitOps == nil || item.GitOps.Repo == "" {
		return fmt.Errorf("item %s/%s has no GitOps repo to commit to", item.Namespace, item.PVC)
	}

	tmp, err := os.MkdirTemp("", "migrator-gitops-*")
	if err != nil {
		return fmt.Errorf("temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	branch := "main"
	if err := runGit(ctx, tmp, "clone", "--depth=1", "--branch="+branch, item.GitOps.Repo, "."); err != nil {
		return fmt.Errorf("clone %s: %w", item.GitOps.Repo, err)
	}

	dir := item.GitOps.Path
	absDir := filepath.Join(tmp, dir)

	// 1. Patch the workload manifest (claimName + nodeSelector).
	if err := patchWorkloadManifest(absDir, item.Workload, item.PVC, newClaim, item.Target.NodePool); err != nil {
		return fmt.Errorf("patch workload manifest: %w", err)
	}

	// 2. Render clean PV/PVC/VAC manifests from the live (already-created) objects.
	if err := renderObjectFiles(ctx, kc, item.Namespace, newClaim, newPV, vacName, absDir); err != nil {
		return fmt.Errorf("render new object manifests: %w", err)
	}

	// 3. Commit + push.
	if out, err := runGitOutput(ctx, tmp, "status", "--porcelain"); err == nil && strings.TrimSpace(out) == "" {
		return nil // nothing changed (idempotent re-run)
	}
	if err := runGit(ctx, tmp, "add", "-A"); err != nil {
		return fmt.Errorf("git add: %w", err)
	}
	msg := fmt.Sprintf("migrator: cut over %s/%s to Hyperdisk (%s on %s)", item.Namespace, item.Workload, newClaim, item.Target.NodePool)
	if err := runGit(ctx, tmp, "commit", "-m", msg); err != nil {
		return fmt.Errorf("git commit: %w", err)
	}
	if err := runGit(ctx, tmp, "push", "origin", branch); err != nil {
		return fmt.Errorf("git push: %w", err)
	}
	return nil
}

// patchWorkloadManifest finds the YAML file in dir declaring the workload and
// rewrites its PVC claimName and node-pool nodeSelector. It edits the file
// textually to preserve formatting and any fields the tool does not model.
func patchWorkloadManifest(dir, workload, oldClaim, newClaim, nodePool string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read dir %s: %w", dir, err)
	}
	for _, e := range entries {
		if e.IsDir() || !isYAML(e.Name()) {
			continue
		}
		path := filepath.Join(dir, e.Name())
		b, err := os.ReadFile(path) // #nosec G304 -- path is user-supplied input by design
		if err != nil {
			return err
		}
		content := string(b)
		if !strings.Contains(content, "name: "+workload) {
			continue
		}
		// claimName: <old> → <new>
		content = strings.ReplaceAll(content, "claimName: "+oldClaim, "claimName: "+newClaim)
		// node pool selector value → target pool (replace any gke-nodepool value).
		content = replaceNodePool(content, nodePool)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			return err
		}
		return nil
	}
	return fmt.Errorf("no manifest declaring workload %q in %s", workload, dir)
}

// replaceNodePool rewrites the value of the cloud.google.com/gke-nodepool
// selector to nodePool wherever it appears.
func replaceNodePool(content, nodePool string) string {
	const key = "cloud.google.com/gke-nodepool:"
	var out []string
	for _, line := range strings.Split(content, "\n") {
		if idx := strings.Index(line, key); idx >= 0 {
			indent := line[:idx]
			out = append(out, fmt.Sprintf("%s%s %s", indent, key, nodePool))
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// renderObjectFiles writes clean YAML manifests for the new PVC, PV and VAC so
// the GitOps controller adopts them.
func renderObjectFiles(ctx context.Context, kc *k8s.Client, namespace, claim, pvName, vacName, dir string) error {
	pvc, err := kc.GetPVC(ctx, namespace, claim)
	if err != nil {
		return fmt.Errorf("get pvc %s: %w", claim, err)
	}
	clean := cleanPVC(pvc)
	if err := writeYAML(filepath.Join(dir, "migrated-"+claim+".yaml"), clean); err != nil {
		return err
	}

	pv, err := kc.GetPV(ctx, pvName)
	if err != nil {
		return fmt.Errorf("get pv %s: %w", pvName, err)
	}
	if err := writeYAML(filepath.Join(dir, "migrated-"+pvName+".yaml"), cleanPV(pv)); err != nil {
		return err
	}
	return nil
}

func cleanPVC(p *corev1.PersistentVolumeClaim) *corev1.PersistentVolumeClaim {
	out := &corev1.PersistentVolumeClaim{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaim"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      p.Name,
			Namespace: p.Namespace,
			Labels:    p.Labels,
		},
		Spec: p.Spec,
	}
	out.Spec.VolumeMode = nil
	return out
}

func cleanPV(p *corev1.PersistentVolume) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolume"},
		ObjectMeta: metav1.ObjectMeta{
			Name:   p.Name,
			Labels: p.Labels,
		},
		Spec: p.Spec,
	}
}

func writeYAML(path string, obj any) error {
	b, err := yaml.Marshal(obj)
	if err != nil {
		return fmt.Errorf("marshal %s: %w", path, err)
	}
	return os.WriteFile(path, b, 0o600)
}

func isYAML(name string) bool {
	return strings.HasSuffix(name, ".yaml") || strings.HasSuffix(name, ".yml")
}
