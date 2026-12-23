# Development Guide

## Prerequisites

- Go 1.25+
- Podman (or Docker, set `CONTAINER_TOOL=docker`)
- `oc` or `kubectl` CLI
- Access to an OpenShift cluster on vSphere (for integration testing)

## Building

```bash
# Build the operator binary
make build

# Build the container image
make operator-image IMG=<registry>/vcf-migration-operator:dev
```

## Code Generation

After modifying types in `api/v1alpha1/`:

```bash
# Regenerate DeepCopy methods and CRD manifests
make generate manifests
```

This runs `controller-gen` to produce:
- `zz_generated.deepcopy.go` — DeepCopy implementations
- `config/crd/bases/` — CRD YAML
- `config/rbac/role.yaml` — ClusterRole from `//+kubebuilder:rbac` markers

## Running Locally

```bash
# Install CRDs, then run the controller against your current kubeconfig
make install
make run
```

The controller listens on `:8081` (health) and `:8443` (metrics).

## Deploying to a Cluster

```bash
# Build, push, and deploy
make operator-image operator-push IMG=<registry>/vcf-migration-operator:dev
make deploy IMG=<registry>/vcf-migration-operator:dev
```

Everything deploys to the `openshift-vcf-migration` namespace.

## Testing

### Tests

```bash
make test
```

Uses Ginkgo/Gomega with `envtest` (local etcd + apiserver, Kubernetes v1.35.0 binaries). vSphere operations are tested against the govmomi simulator.

Test files live alongside the code they test:
- `internal/controller/*_test.go`
- `internal/vsphere/*_test.go`
- `internal/openshift/*_test.go`
- `internal/metadata/*_test.go`

### End-to-End Tests

```bash
# Creates a Kind cluster, builds/loads the image, and runs tests
RUN_E2E=true make test-e2e

# Tear down the Kind cluster afterward
make cleanup-test-e2e
```

### Linting

```bash
make lint        # Check
make lint-fix    # Auto-fix
```

Uses golangci-lint v2.1.0. Config in `.golangci.yml`.

## OLM Bundle

```bash
# Regenerate bundle manifests from current CRDs/RBAC
make bundle

# Build and push bundle + catalog images
make bundle-build bundle-push BUNDLE_IMG=<registry>/vcf-migration-operator-bundle:v0.1.0 IMG=<registry>/vcf-migration-operator:v0.1.0
make catalog-build catalog-push CATALOG_IMG=<registry>/vcf-migration-operator-catalog:v0.1.0
```

`make bundle-verify` checks that the bundle is up-to-date with the current code.

### Consolidated bundle build

A single `bundle.Dockerfile` drives both local and Konflux bundle builds. Its
builder stage substitutes the operator image reference in the committed bundle
manifests (`ARG ORIGINAL_IMG` → `ARG IMG`) before copying them into the final
`FROM scratch` image, and sets the bundle ownership (`--chown=1001:0`) and
runtime user (`USER 1001:0`).

- `operator-sdk` regenerates the `FROM scratch` stage on every `make bundle`.
  The target snapshots `bundle.Dockerfile` beforehand and passes it to
  `hack/patch-bundle-dockerfile.sh`, which preserves the builder stage verbatim
  and re-appends the rewritten COPY/USER directives and Red Hat labels. The
  script is idempotent, so `make bundle-verify` stays stable.
- The builder stage — including the `ARG IMG` operator digest (maintained by
  Konflux image automation) and the `go-toolset` base image — lives in
  `bundle.Dockerfile` and is never regenerated, so base-image bumps and digest
  nudges are preserved. An `@sha256:placeholder` default fails the build fast;
  an unsuccessful substitution fails explicitly.
- Override the image for local builds with `make bundle-build IMG=<ref>` (passed
  through as the `IMG` build argument). `hack/create-bundle-index-image.sh` uses
  the same substitution path.
- Regression tests: `python3 hack/test-patch-bundle-dockerfile.py`.

## Adding a New Reconciliation Phase

1. Add a condition constant in `api/v1alpha1/vmwarecloudfoundationmigration_types.go`:
   ```go
   const ConditionMyPhase = "MyPhase"
   ```

2. Add it to `conditionOrder` in `internal/controller/vmwarecloudfoundationmigration_controller.go`.

3. Write the handler function:
   ```go
   func (r *VmwareCloudFoundationMigrationReconciler) ensureMyPhase(
       ctx context.Context,
       migration *v1alpha1.VmwareCloudFoundationMigration,
   ) (string, ctrl.Result, error) {
       // Do work...
       return "phase complete", ctrl.Result{}, nil
   }
   ```

4. Register the handler in the `handlers` map inside `Reconcile()`.

5. Regenerate manifests: `make generate manifests`

6. Add tests in `internal/controller/`.

## Modifying vSphere Operations

vSphere operations live in `internal/vsphere/`. Tests use govmomi's simulator:

```go
simulator.Test(func(ctx context.Context, c *vim25.Client) {
    // c is a real govmomi client pointed at the in-process simulator
})
```

## Modifying OpenShift Operations

OpenShift operations live in `internal/openshift/`. Each manager type (`InfrastructureManager`, `MachineManager`, etc.) takes injected Kubernetes/OpenShift clients for testability.

## Key Makefile Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `IMG` | `registry.ci.openshift.org/origin/vcf-migration-operator:latest` | Operator image |
| `CONTAINER_TOOL` | `podman` | Container build tool |
| `VERSION` | `0.1.0` | Project version |
| `CHANNELS` | `dev-preview` | OLM bundle channel |
| `KIND_CLUSTER` | `vcf-migration-operator-test-e2e` | Kind cluster name for e2e |
| `ENVTEST_K8S_VERSION` | `1.35.0` | Kubernetes version for envtest |

## CI

- **OpenShift CI**: `.ci-operator.yaml` — builds on `rhel-9-release-golang-1.25-openshift-4.22`
- **Tekton/Konflux**: `.tekton/` — pipelines for PR validation and push builds
- `make verify-diff` ensures no uncommitted generated files in CI
