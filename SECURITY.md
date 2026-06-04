# Security Policy

## Reporting a vulnerability

Please **do not** open a public issue for security vulnerabilities.

Report privately via [GitHub Security Advisories](https://github.com/miticojo/gke-hyperdisk-migrator/security/advisories/new), or open a minimal issue asking maintainers to contact you (without details).

We aim to acknowledge reports within 5 business days and to provide a fix or mitigation timeline after triage.

## Scope & threat model

This is a CLI that mutates Compute Engine disks and Kubernetes objects. Relevant considerations:

- **Credentials** are never logged. Authentication uses Application Default Credentials, or an OAuth2 token supplied via `MIGRATOR_ACCESS_TOKEN` (env only, never persisted).
- **Plan files** drive privileged actions. Treat `plan.yaml` as trusted input: it specifies disk names, node pools, and **hook scripts** that the tool executes (`gates.appConsistencyHook`, `gates.healthHook`). Only run plans you authored or reviewed.
- **GitOps mode** pushes commits to the configured repository using your local Git/`gh` credentials.
- Read-only commands (`assess`, `plan`, `verify`) never mutate cluster or cloud state.

## Supported versions

The latest tagged release receives security fixes.

## Static analysis

Every change is scanned in CI with `govulncheck`, `gosec`, `staticcheck`, `golangci-lint`, and a secret scan. See `.github/workflows/security.yml`.

## Known items

- `govulncheck` may report **standard-library** advisories tied to the exact Go
  patch release used to build (e.g. `crypto/x509`, `net/textproto`, `mime`).
  These are resolved by building with the latest Go patch; release binaries and
  CI use the current `stable` toolchain. No application code is affected.
