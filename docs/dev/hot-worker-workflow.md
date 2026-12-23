# Hot worker orchestration (PR 6)

Target qualification range: OCP 4.20–5.1. Hot VMotion supports only standard HA
clusters: three dedicated control-plane nodes plus workers (enforced at
planning by `validateVMotionNodeRoles`). SingleReplica (SNO), DualReplica
compact, and External `ControlPlaneTopology` values are out of scope; the
operator is therefore deployed with `replicas: 2`, required hostname
anti-affinity, and a `minAvailable: 1` PDB as mandated by the
[first-release design](../plans/upi-cross-vcenter-vmotion-design.md) §10.
The private controller entry point is
`reconcileHotWorkers(ctx, migration, backend, operatorNamespace, deploymentName)`.
It accepts the combined native backend contract and the actual installed operator
identity. Missing dependencies/identity block admission; there is no permissive
fallback or new feature flag.

**The public VMotion selector remains planning-only.** No production caller or
native-backend bootstrap is added here. This is workers-only orchestration, not
supported end-to-end migration: control-plane, Cold, completion/source cleanup
and release qualification remain later stages. Installing this branch does not
enable VM relocation.

## Durable sequence

- Choose pending workers by name; resume the existing Preparing/Aborting/
  Migrating/WaitingForNode worker first. Multiple active workers or failed states block.
- Before the first worker starts, reuse shared configuration/checkpointed
  consumer preparation and persist its conditions with stale-writer guards.
- Validate all frozen Node names, UIDs, providerIDs, BIOS UUIDs, roles, mode and
  destination fields against live membership/spec. Recheck Machine API ownership.
- Require current preparation revision, original consumer UID replacement,
  replacement MCO readiness and nonzero required vSphere consumer groups.
- Check feature gate/upgrade state, required operators, operator stability,
  MachineConfigPool convergence, interfering rollout resources and storage
  management/PVs. This stage rejects `migrateStorage: true` rather than silently
  bypassing storage-plan integration.
- Require an owned Ready off-node operator replica and current PDB allowance.
  Re-resolve live source compute-resource ownership/mapping and require exact
  source VM identity/location/power plus native feasibility with no findings.
- Persist Preparing before disruption; preserve frozen original scheduling state.
  Cordon with execution ownership, then use UID-preconditioned policy/v1 eviction.
  Respect PDB refusal, unmanaged-pod blockers and pod termination waits.
- On transient pre-claim admission failure after Preparing (e.g., an operator
  briefly reporting Progressing while pods reschedule after drain), retry
  admission in Preparing and retain the execution-owned cordon up to the
  Preparing deadline (`StartedAt + 30m`). On non-transient pre-claim admission
  failure after Preparing — or if transient retries exceed the Preparing
  deadline — persist Aborting before restoring scheduling. Resume Aborting
  without admission or re-cordon; retry only restoration/status persistence,
  then stop at Failed. Preserve pre-existing or externally owned cordons. No
  automatic retry/reset: repair admission and explicitly recover/replan; a new
  execution is valid only if live topology still satisfies planning (previously
  moved Nodes may require manual recovery).
- Repeat admission/feasibility after drain; recheck drain before claiming.
  Atomically persist Migrating with the single durable relocation claim. Only its
  acknowledged owner submits. Existing ambiguous-outcome intervention semantics
  prohibit replay. Hot never shuts down or powers on a VM.
- Observe the owner-scoped task. Terminal Hot worker success can hand off from
  action reconciliation to recovery; pause/stale/failed/unknown states cannot
  use that handoff to claim another operation.
- Persist recovery start/WaitingForNode before fallible observations, independently
  of the post-relocation Lease baseline. Store start at microsecond precision,
  rounded forward, and check expiry before destination/Lease reads.
- Verify destination BIOS UUID, power, pool/datastore/network paths and host/pool
  compute-resource ownership. Capture the Node-owned Lease UID/renewTime only
  after that verification.
- Require a strictly newer renewal from the same Lease, later than recovery
  start, with unchanged Node UID/providerID/worker role and Ready. Lease/Node
  replacement cannot establish continuity. Reverify destination each pass.
- Restore only the execution-owned cordon when the frozen Node was originally
  schedulable; preserve user cordons. Require current Ready at the restore write
  and revalidate Node recovery afterward before persisting Succeeded/counters.
  A six-hour recovery deadline remains fixed across retries; expiry blocks
  recovery and requires intervention rather than resubmission.

Kubernetes mutation boundaries reread authoritative migration UID, generation,
Running state, frozen execution, active action and worker progress. Pause permits
submitted-action observation, not scheduling/status progression. The established
claim policy still authorizes its single submission after claim acknowledgement.
Individual reconciles are bounded; leader loss after a claim never grants replay.
Known submission results get a separate bounded status-write context even if the
mutation context expires. Persistence failure never retries the mutation.

## Validation and outstanding qualification

Lint, manager build, bundle validation and direct-install rendering are static
checks, not runtime evidence. Regression cases were authored for serial ordering,
recovery across reconciles, stale Ready/Lease, replaced Lease, pause, concurrent
progress invalidating permission, missing admission, ambiguous-action no-replay
and owned-cordon restoration. Existing native, execution, drain and availability
cases cover lower-level behaviors. **No Go tests, simulator tests or race tests
were executed**, per instruction; there is no claim that these cases pass.

Before enabling this workflow, run its tests and leader-loss/pause/PDB integration
matrix, qualify selector coverage and actual consumer reload behavior on each
intended OCP build, and qualify vSphere cross-vCenter permissions/trust/placement.
Deleting a static-pod mirror plus observing Ready replacement is still only a
reload proxy, not proof that its underlying process reloaded configuration.
Full selector enablement must wait for the remaining role/mode safety stages.
