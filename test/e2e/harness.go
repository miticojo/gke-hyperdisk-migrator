//go:build e2e

// SPDX-License-Identifier: Apache-2.0
// Package e2e contains end-to-end tests for the GKE PD → Hyperdisk migrator
// (docs/design.md §10). These tests require a real GKE cluster and real Compute
// Engine resources; they are gated by the "e2e" build tag.
package e2e

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/k8s"
)

// Config holds the parameters needed to run e2e tests. It is populated from
// environment variables so the same binary works in CI and ad-hoc.
type Config struct {
	Project        string
	Cluster        string
	Location       string
	KubeContext    string
	SourceNodePool string // N2 node pool
	TargetNodePool string // N4 node pool
	Namespace      string // ephemeral test namespace
}

// LoadConfigFromEnv reads configuration from environment variables.
func LoadConfigFromEnv() (*Config, error) {
	cfg := &Config{
		Project:        os.Getenv("MIGRATOR_E2E_PROJECT"),
		Cluster:        os.Getenv("MIGRATOR_E2E_CLUSTER"),
		Location:       os.Getenv("MIGRATOR_E2E_LOCATION"),
		KubeContext:    os.Getenv("MIGRATOR_E2E_KUBE_CONTEXT"),
		SourceNodePool: os.Getenv("MIGRATOR_E2E_SOURCE_NODE_POOL"),
		TargetNodePool: os.Getenv("MIGRATOR_E2E_TARGET_NODE_POOL"),
		Namespace:      os.Getenv("MIGRATOR_E2E_NAMESPACE"),
	}
	if cfg.Namespace == "" {
		cfg.Namespace = fmt.Sprintf("migrator-e2e-%d", time.Now().Unix())
	}
	return cfg, nil
}

// KubeContextName returns the explicit kube context to use, auto-deriving the
// GKE context name from project/location/cluster when not set explicitly. This
// avoids any reliance on the current-context in ~/.kube/config, which can
// change mid-run if another terminal switches contexts.
func (c *Config) KubeContextName() string {
	if c.KubeContext != "" {
		return c.KubeContext
	}
	// GKE context name convention: gke_<project>_<location>_<cluster>
	return fmt.Sprintf("gke_%s_%s_%s", c.Project, c.Location, c.Cluster)
}

// NewK8sClient builds a k8s client pinned to the explicit kube context.
func (c *Config) NewK8sClient(ctx context.Context) (*k8s.Client, error) {
	return k8s.NewFromKubeconfig(c.KubeContextName())
}

// Validate checks that required fields are set.
func (c *Config) Validate() error {
	if c.Project == "" {
		return fmt.Errorf("MIGRATOR_E2E_PROJECT is required")
	}
	if c.Cluster == "" {
		return fmt.Errorf("MIGRATOR_E2E_CLUSTER is required")
	}
	if c.Location == "" {
		return fmt.Errorf("MIGRATOR_E2E_LOCATION is required")
	}
	if c.SourceNodePool == "" {
		return fmt.Errorf("MIGRATOR_E2E_SOURCE_NODE_POOL is required")
	}
	if c.TargetNodePool == "" {
		return fmt.Errorf("MIGRATOR_E2E_TARGET_NODE_POOL is required")
	}
	return nil
}

// TeardownFunc is returned by setup helpers and should be deferred.
type TeardownFunc func()

// Must is a test helper that panics on error.
func Must(err error) {
	if err != nil {
		panic(err)
	}
}
