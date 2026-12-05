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

## Implemented prerequisites and integration

- `reconcileVMotionAction` hands matching terminal Hot worker success to recovery
  only while Running. Pause, stale evidence, failures and interventions cannot
  authorize a new claim. Hot claims persist Migrating atomically with the action.
- `VMotionVM` observations include pool/datastore/network paths and host ownership.
  Destination verification requires all frozen placement evidence, not just UUID
  and power. The native adapter and focused fixtures were updated.
- Per-node status carries bounded Lease UID/renewTime/recovery-start fields;
  DeepCopy/CRD/bundle artifacts are generated. The private workflow captures its
  baseline after verified relocation and requires a strictly newer same-Lease
  renewal after recovery start. Replaced Leases/Nodes cannot establish continuity.
- `reconcileHotWorkers` integrates serial admission, checkpointed preparation,
  guarded cordon/eviction, repeated feasibility, existing claims and recovery.
  Recovery expiry persists intervention; it does not reset the deadline or replay.
  Namespace/deployment identity and required clients must be supplied explicitly.
  `migrateStorage: true` remains blocked until storage-plan integration is added.
- Public dispatch remains planning-only, with no production caller/bootstrap for
  the private worker workflow. Details: `docs/dev/hot-worker-workflow.md`.

Safety boundaries: user subsequently authorized fixing FD-topology and
zero-consumer readiness gaps. Shared collision validation and nonzero required
consumer groups are now implemented; live selector/reload qualification remains
outstanding. Optional CSI absence is not proof of Removed management state:
normal storage/preflight checks still apply. Missing placement or health evidence
must block, never become an assumed pass. Runtime qualification, independent
review and test execution remain outstanding.
