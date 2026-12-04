# PR 6: Hot worker orchestration

Implements the existing PR 6 scope without wiring the public VMotion selector.
Current branch and prerequisite commits remain intact. Target lab OCP 4.20–5.1;
no tests may be executed, only lint/build/manifest validation.

Use durable per-worker state and existing action claims. Stable worker ordering;
only one worker is prepared/migrated/recovered at a time. Protected drain uses
policy/v1 eviction, never direct workload-pod deletion. Original cordons are
preserved; only execution-owned cordons may be restored. Mutations require fresh
Running/UID/generation permission. Pause permits observation but no new mutations.

Sequence: validate frozen live identities/ownership and shared preparation;
require healthy off-node operator and fresh native feasibility; record Preparing;
cordon/drain; repeat admission and feasibility; durable RelocateVM claim; observe
without replay; verify destination identity/placement/power; establish a
post-relocation Node Lease baseline; require a later renewal from the same Lease
and preserved Node UID/providerID plus Ready; restore owned scheduling; complete.

Reuse existing managers/claim implementation, not kubectl subprocesses, a new
queue or dependency. Persist workflow evidence with bounded API fields rather
than overloading human-readable messages. No shutdown, power-on, control-plane
mutation, source cleanup or selector enablement.

## Required prerequisite changes found in source

- `reconcileVMotionAction` currently consumes reconciliation even after terminal
  success. Adjust handoff so completed-action observation can advance worker
  recovery without permitting a second claim or weakening pause observation.
- `VMotionVM` currently has no observed datastore/network paths. Extend the
  internal read-only observation contract and native adapter so destination
  verification checks frozen pool, datastore, network and host-cluster ownership,
  not just BIOS UUID and power. Update affected fake backends and fixtures.
- Add bounded per-node recovery Lease UID/renewTime baseline to status and
  regenerate DeepCopy/CRD/bundle artifacts. Capture baseline after verified
  relocation, not before submission. Require same Lease UID and a newer renewal;
  a replaced Lease or Node cannot establish recovery.

Safety boundaries: user subsequently authorized fixing FD-topology and
zero-consumer readiness gaps. Shared collision validation and nonzero required
consumer groups are now implemented; live selector/reload qualification remains
outstanding. Optional CSI absence is not proof of Removed management state:
normal storage/preflight checks still apply. Missing placement or health evidence
must block, never become an assumed pass. Runtime qualification, independent
review and test execution remain outstanding.
