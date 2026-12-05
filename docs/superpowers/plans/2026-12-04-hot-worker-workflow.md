# Hot Worker Workflow Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans. Steps use checkbox syntax for tracking.

**Goal:** Implement private PR 6 Hot-worker orchestration without enabling unqualified VM disruption.
**Architecture:** Reuse durable execution claims, PR 5 checkpoints/availability, typed Kubernetes eviction and Lease observations. Add bounded recovery evidence and native placement observations, then connect through a private worker workflow; public VMotion dispatch stays blocked.
**Tech Stack:** Go, controller-runtime, typed Kubernetes clients, govmomi; no dependencies.
**Spec:** `docs/superpowers/specs/2026-12-04-hot-worker-workflow-design.md`.

## Global Constraints

- Stay on current branch; preserve prerequisite commits and unrelated edits.
- No test execution; author tests, run lint/build and packaging validation only.
- Logical signed-off commits as work proceeds; no pushes.
- User authorized fixing the previously deferred FD-topology/zero-consumer gaps; implemented in `d58a768a1`. Live qualification remains required.
- No public selector enablement, Cold operations, control-plane mutation or source cleanup.

## Review Focus

Replacement Nodes/pods/Leases must not inherit mutation/recovery authority; PDB refusal must wait; replay after unknown submission must remain impossible; pause must stop scheduling mutations; incomplete placement or admission evidence must block.

### Task 1: Commit existing prerequisite work

- [x] Lint/build existing PR 4/5 tree.
- [x] Commit native adapter/tests/docs separately from shared preparation and operator HA/packaging. `ed63ce08d` and `bf6967af8`; unrelated edits preserved.

### Task 2: Protected Node scheduling and drain

**Files:** `internal/openshift/node_migration.go`, `internal/openshift/node_migration_test.go`, controller RBAC markers/generated packaging.
**Interfaces:** `NewNodeMigrationManager(kubernetes.Interface)`; context-first cordon, drain and scheduling restoration methods with frozen Node UID and execution ownership token.
- [x] Author cases for UID drift, pre-existing cordon, ownership mismatch, PDB refusal, DaemonSet/mirror skips and emptyDir/unmanaged-pod refusal. Tests not executed.
- [x] Implement UID-checked Node updates and policy/v1 eviction only; check execution permission before every mutation.
- [x] Lint/build; commit this independently useful primitive as `e4798faeb`.

### Task 3: Destination observations and persisted recovery baseline

**Files:** `internal/vsphere/list.go`, `internal/vsphere/vmotion.go`, tests, `api/v1alpha1/vmwarecloudfoundationmigration_types.go`, generated DeepCopy/CRDs/bundle.
**Interfaces:** extend internal VMotionVM with observed pool/datastore/network paths and host owner; per-node status records Lease UID and post-relocation renewal baseline.
- [x] Author placement and Lease replacement/stale-renewal cases. Tests not executed.
- [x] Implement scoped placement observations and bounded persisted baseline fields; regenerate artifacts. Recovery validators require full destination placement and a fresh same-Lease renewal; automatic baseline capture belongs to Task 4.
- [x] Lint/build; commit observations as `83fcf4b12`, API/recovery validation as `070bff77b`.

### Task 4: Private Hot-worker workflow

**Files:** `internal/controller/vmotion_workflow.go`, tests, terminal-action handoff in existing execution code.
**Interfaces:** consumes existing claim/observation, preparation checkpoint and availability/drain primitives; no public runtime opt-in.
- [x] Select stable worker order; preserve one workflow/action in flight.
- [x] Require fresh identity/ownership/configuration/health admission, native feasibility, protected drain and repeated admission before claim.
- [x] Observe existing claims across pause/restart without replay. Verify full destination placement, establish post-relocation Lease baseline, require fresh same-Lease renewal, then restore owned scheduling and complete.
- [x] Keep unresolved admission gates hard-blocking rather than adding permissive placeholders.
- [x] Lint/build; commit coherent workflow chunks with actual validation evidence. Runtime tests remain unexecuted, not a satisfied merge gate.

### Task 5: Handoff

- [x] Document implemented versus blocked qualification gates, inspect staged paths and user-edit hashes. See `docs/dev/hot-worker-workflow.md`.
- [x] Final lint/build/diff and bundle/direct-install checks; tests intentionally not executed. User-edit hashes unchanged.

## Execution record

Initial five code commits created, followed by admission fixes `d58a768a1`,
terminal handoff `468b8572a`, private orchestration `3d04288a5` and
cross-role preparation interlock `58be96f4a`.
Ruling: worker selection also rejects nonterminal/failed control-plane progress
without an active VM action; preparation must be serial across roles. Latest `make generate`, `make bundle`, `make lint`,
manager Go build and `git diff --check` passed. Go tests/race tests not run.
Container image build not run. User Dockerfile/go.mod/QE content hashes unchanged.
No pushes, live-cluster actions, production drain calls or VMotion enablement.
Task 4 code is now implemented: private serial orchestration, terminal-action
handoff, admission, automatic post-relocation baseline capture and recovery.
This implementation has static validation only, not runtime qualification.
User subsequently authorized fixing topology/readiness checks. Shared validation
now rejects same-name FD configuration/topology collisions before preparation
writes. Readiness requires nonzero CCM/CCM-operator/KCM groups and rejects
terminating Ready pods; alternate CCM selectors aggregate by namespace.
Optional storage/CSI absence still needs storage/preflight management-state
admission. Tests authored for collision rejection before writes, required-group
absence, CCM variants and terminating pods; not executed. No production workflow
was enabled. Private orchestration now integrates these helpers, but is not
called by production dispatch. No independent review, image build or live-cluster
qualification was performed. Public selector enablement remains a later stage.

