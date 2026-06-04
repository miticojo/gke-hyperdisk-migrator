// SPDX-License-Identifier: Apache-2.0
package gitops

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
)

// PRResult describes the outcome of a PR creation.
type PRResult struct {
	PRURL   string
	Branch  string
	Patches []string // IDs of applied patches
}

// CreatePatchedBranch creates a temporary Git clone of the GitOps repo,
// applies the plan patches, commits, pushes, and creates a PR.
// Uses the git CLI (assumes the user has git + gh configured).
func CreatePatchedBranch(ctx context.Context, repo, baseBranch, branch string, patches []plan.GitOpsPatch) (*PRResult, error) {
	tmpDir, err := os.MkdirTemp("", "gitops-pr-*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	// Clone the repo.
	if err := runGit(ctx, tmpDir, "clone", "--depth=1", "--branch="+baseBranch, repo, "."); err != nil {
		return nil, fmt.Errorf("clone repo: %w", err)
	}

	// Create a feature branch.
	if err := runGit(ctx, tmpDir, "checkout", "-b", branch); err != nil {
		return nil, fmt.Errorf("create branch: %w", err)
	}

	// Apply each patch as a file change.
	var appliedIDs []string
	for _, patch := range patches {
		if err := applyPatch(tmpDir, patch); err != nil {
			return nil, fmt.Errorf("apply patch %s: %w", patch.ID, err)
		}
		appliedIDs = append(appliedIDs, patch.ID)
	}

	// Check if anything changed.
	output, err := runGitOutput(ctx, tmpDir, "status", "--porcelain")
	if err != nil {
		return nil, fmt.Errorf("git status: %w", err)
	}
	if strings.TrimSpace(output) == "" {
		return &PRResult{Branch: branch, Patches: appliedIDs}, nil
	}

	// Commit and push.
	if err := runGit(ctx, tmpDir, "add", "-A"); err != nil {
		return nil, fmt.Errorf("git add: %w", err)
	}
	commitMsg := fmt.Sprintf("migrator: apply %d patch(es) for Hyperdisk migration\n\nPatches: %s",
		len(patches), strings.Join(appliedIDs, ", "))
	if err := runGit(ctx, tmpDir, "commit", "-m", commitMsg); err != nil {
		return nil, fmt.Errorf("git commit: %w", err)
	}
	if err := runGit(ctx, tmpDir, "push", "origin", branch); err != nil {
		return nil, fmt.Errorf("git push: %w", err)
	}

	// Create PR with gh CLI.
	prURL := ""
	prOutput, err := runGHOutput(ctx, tmpDir, "pr", "create",
		"--base", baseBranch,
		"--head", branch,
		"--title", commitMsg,
		"--body", "Automated migration PR by gke-hyperdisk-migrator.\n\nReview and merge to apply the changes.",
		"--fill-first",
	)
	if err == nil {
		prURL = strings.TrimSpace(prOutput)
	}

	return &PRResult{PRURL: prURL, Branch: branch, Patches: appliedIDs}, nil
}

// applyPatch writes a patch change to the working directory. The patch Change
// map contains file paths as keys and new content (or "delete: true") as values.
func applyPatch(baseDir string, patch plan.GitOpsPatch) error {
	for path, value := range patch.Change {
		fullPath := filepath.Join(baseDir, path)
		switch v := value.(type) {
		case string:
			if err := os.MkdirAll(filepath.Dir(fullPath), 0o750); err != nil {
				return fmt.Errorf("mkdir %s: %w", filepath.Dir(fullPath), err)
			}
			if err := os.WriteFile(fullPath, []byte(v), 0o600); err != nil {
				return fmt.Errorf("write %s: %w", path, err)
			}
		case map[string]any:
			if del, ok := v["delete"]; ok && del == true {
				if err := os.Remove(fullPath); err != nil && !os.IsNotExist(err) {
					return fmt.Errorf("delete %s: %w", path, err)
				}
			}
		}
	}
	return nil
}

func runGit(ctx context.Context, dir string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...) // #nosec G204 -- fixed tool/user-supplied hook, positional args, no shell
	cmd.Dir = dir
	cmd.Stderr = os.Stderr
	if b, err := cmd.Output(); err != nil {
		return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, string(b))
	}
	return nil
}

func runGitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...) // #nosec G204 -- fixed tool/user-supplied hook, positional args, no shell
	cmd.Dir = dir
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = nil
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return buf.String(), nil
}

func runGHOutput(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "gh", args...) // #nosec G204 -- fixed tool/user-supplied hook, positional args, no shell
	cmd.Dir = dir
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = nil
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("gh %s: %w", strings.Join(args, " "), err)
	}
	return buf.String(), nil
}
