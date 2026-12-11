# API Reference

**Group:** `migration.openshift.io`
**Version:** `v1alpha1`
**Kind:** `VmwareCloudFoundationMigration`
**Short name:** `vcfm`
**Scope:** Namespaced

## Spec

- `state` (`MigrationState`, optional, default `Pending`): accepts `Pending`, `Planning`, `Running`, or `Paused`. `Planning` runs only the non-disruptive checks; the full migration workflow executes only when `Running`.
- `migrateStorage` (`bool`, optional, default `false`): migrate vSphere CSI volumes along with compute nodes. When `false`, vSphere CSI persistent volumes block the migration during preflight. Only storage planning is implemented; when `true`, `Running` stops with `Ready=False`, reason `StorageExecutionUnsupported`, before any disruptive condition. It cannot be enabled once `status.startTime` is set; if a started migration somehow has it enabled, the reconciler still stops with `StorageExecutionUnsupported` instead of reporting completion.
- `targetVCenterCredentialsSecret` (`SecretReference`, required): Secret with target vCenter credentials.
- `failureDomains` (`[]VSpherePlatformFailureDomainSpec`, required, minimum one): target failure domains, using the OpenShift `configv1` type.
- `failureDomainMappings` (`[]FailureDomainMapping`, optional): maps source failure domain names (from `Infrastructure`) to destination `failureDomains` entries. Required unless exactly one source and one destination failure domain exist; must cover every failure domain exactly once.
- `nodeMigration` (`NodeMigrationSpec`, optional): selects Recreate or the VMotion API shape. When omitted, retains MachineSet/CPMS replacement. VMotion requires both roles, explicit matching Hot/Cold modes, and serial worker availability. API shape does not mean controller execution is implemented. See [Node Migration API](node-migration-api.md).
- `storage` (`StorageMigrationSpec`, optional): configures CNS volume data migration. Can only be set when `migrateStorage` is `true`.

### Storage planning admission

The `assets/admission` ValidatingAdmissionPolicy rejects initially setting
`Running` with `migrateStorage: true` unless:

- The existing object is in `Planning`.
- `InfrastructurePrepared` and `StoragePlanned` are both `True` with reason
  `Completed`, and both have `observedGeneration` equal to the existing object's
  `metadata.generation`.
- Only `spec.state` changes. A destination or other configuration edit requires
  another successful planning pass before starting.

Creating directly in `Running` with storage enabled is rejected. Set
`migrateStorage: true` in `Planning`, wait for current successful conditions,
then patch only the state:

```bash
oc patch vcfm cluster -n openshift-vcf-migration --type merge \
  -p '{"spec":{"state":"Running"}}'
```

While a storage-enabled migration is in `Running` and `status.startTime` is
unset, the admission policy rejects spec edits that leave it in `Running`,
including changes to `spec.nodeMigration.recoveryRequest`. Return the migration
to `Planning` to edit the request and obtain a fresh plan before setting
`Running` again.

After `status.startTime` is set, a later live blocker does not prevent pause or
resume. Status reports, metadata edits, and deletion are not gated by plan
readiness. Non-storage migrations retain their existing start behavior.

### Transition validation

The CRD enforces these rules on every installation path, including OLM:

- A migration with `migrateStorage: true` must be created in `Pending` or
  `Planning`. Status supplied on create is discarded.
- `migrateStorage` and `storage` can change, in either direction, only while
  `status.startTime` is unset and both the existing and requested states are
  `Pending` or `Planning`.
- After `status.startTime` is set, `spec.state` can only change to `Running` or
  `Paused`. The remaining configuration is frozen: credentials reference,
  failure domains and their mappings, node migration engine settings, storage,
  and the storage opt-in. Optional configuration fields cannot be added or
  removed. Reordering mapping entries is allowed. If an existing mapping
  differs from the recorded `status.failureDomainMappings`, it can be repaired
  to exactly match the recorded pairs.
- `spec.nodeMigration.recoveryRequest` is an operational request and can be
  added, changed, or removed even after `status.startTime` is set; the
  controller validates it at runtime. Before start, edits are subject to
  [storage planning admission](#storage-planning-admission).
- Rules compare against the stored object, so status in a spec update cannot
  bypass them. Metadata, finalizer, deletion, and status updates are not
  restricted, and objects started before these rules keep accepting them.

An unstarted migration waiting in `Running` or `Paused` can return to
`Planning` for configuration edits and a fresh plan.

The operator embeds the policy and enforcing binding from `assets/admission`
and reconciles them at startup and continuously, independently of migration CRs.
OLM installs the operator and its permissions, not these unsupported resource
kinds. The source installer also includes the same manifests through
`config/admission`. For either installation path,
[verify admission enforcement](../user/install-with-olm.md#verify-storage-planning-admission-enforcement)
before creating a migration.
The wider transition-hardening work is described in the
[implementation plan](../plans/migration-validation-hardening.md).

### StorageMigrationSpec

- `dataMigrationStrategy` (`VolumeDataMigrationStrategy`, optional, default `Auto`): how volume data is moved. Accepts `Auto` or `Rsync`; `CnsNative` is reserved and cannot currently be selected.
- `storageClassMapping` (`[]StorageClassMapping`, optional): see [StorageClass Mapping](#storageclass-mapping).

### StorageClass Mapping

`spec.storage.storageClassMapping` optionally maps source StorageClass names to
target StorageClass names for destination PVC provisioning. It is intended for
in-tree vSphere source classes and classes pinned to source datastores. With no
matching entry, the destination uses the source PVC's StorageClass.

Each entry requires `source` and `target`, both valid StorageClass names of 1–253
characters. Sources must be unique; multiple sources may share a target, and a
source may map to itself. The target must be a suitable vSphere CSI StorageClass.
Source PVCs and StorageClasses are not modified by the mapping.

```yaml
spec:
  migrateStorage: true
  storage:
    storageClassMapping:
      - source: legacy-vsphere
        target: thin-csi
      - source: datastore-pinned
        target: thin-csi
```

Planning blocks the plan with `StorageClassMappingTargetMissing` when a mapped
target StorageClass does not exist. Planning and execution do not yet apply the
mapping or validate target StorageClass suitability, so per-volume StorageClass
blockers still report the source class.

### MigrationState Enum

- `Pending`: migration has not started.
- `Planning`: the cluster administrator has requested migration planning. The reconciler runs only `InfrastructurePrepared` and `StoragePlanned`, then sets `Ready=False` with reason `PlanComplete` (or `PlanBlocked` when storage blockers exist) and re-checks periodically. Planning is rejected with `PlanningAfterStart` once the migration has started.
- `Running`: migration is actively progressing.
- `Paused`: migration is paused by the user.

### SecretReference

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `name` | `string` | Yes | Secret name |
| `namespace` | `string` | No | Secret namespace (defaults to migration namespace) |

The secret must contain keys in the format `<vcenter-fqdn>.username` and `<vcenter-fqdn>.password`.

### FailureDomainMapping

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `source` | `string` | Yes | Source failure domain name, from the cluster's `Infrastructure` resource |
| `destination` | `string` | Yes | Destination failure domain name, matching an entry in `spec.failureDomains` |

### Failure Domain Mapping Behavior

The effective mapping is resolved at preflight and recorded in
`status.failureDomainMappings`; every later phase uses the recorded value. Until the
migration starts (`status.startTime` is unset, i.e. during `Pending` or `Planning`), the
mapping stays editable: preflight re-runs for each spec generation and replaces the
recorded mapping with the newly resolved one. Once the migration has started, the CRD
rejects adding or removing `spec.failureDomainMappings`. It permits reordering and
repairing an existing mapping to exactly match the recorded source→destination pairs
(see [Transition validation](#transition-validation)).

The controller keeps its runtime check for objects admitted before that rule:
`spec.failureDomainMappings` is only checked for equivalence with the recorded
mapping. Reordering is accepted, and a cleared field is tolerated (the recorded mapping
keeps driving every later phase, and an empty recorded list short-circuits the check
too). Any other difference is rejected with `Accepted=False` and reason
`MappingRejected`, and no phase work runs until the spec matches the recorded mapping
again. A migration created before the field existed
(in-flight operator upgrade) recovers the mapping preflight would have recorded, so
preflight does not need to re-run.

A mapped source failure domain with no source MachineSets is valid and stays empty: no
destination MachineSets are created for it. A mapped failure domain that does carry
capacity but has no verified replacement fails closed before any source MachineSet is
scaled down. Source MachineSets are matched to a failure domain by datacenter and
resource pool, where an empty `topology.resourcePool` means the compute cluster's
`<computeCluster>/Resources` pool, not any pool in the datacenter.

Destination failure domains must not use the source vCenter server. The rollout resolves
the source server from the recorded mapping (never from `Infrastructure.vCenters[0]`) and
refuses to create, scale down, or delete MachineSets on a server configured as a
destination. A generated worker MachineSet name is
`<infrastructureID>-worker-<sanitized destination failure domain name>`, capped at 59
characters (the 63-character Kubernetes label limit less a 4-character reserve for the
`-2`, `-3`, … suffixed copies), so whether the cap is reached depends on the
infrastructure ID length as well as the destination failure domain name. Because the
capped name is derived from the destination failure domain, renaming a destination
failure domain across an operator upgrade can change the generated names.

## Singleton Enforcement

The operator reconciles exactly one resource: `openshift-vcf-migration/cluster` (`SingletonName` /
`SingletonNamespace`, matching the operator deployment namespace). Enforcement is at reconcile
time, not admission: any other `VmwareCloudFoundationMigration` object (wrong name or wrong
namespace) is ignored with `Accepted=False` and a warning event, and no migration side effects
run for it.

## Deletion and Record Retention

The singleton carries the finalizer `migration.openshift.io/record-retention` from its first
reconcile onward. Deleting the resource stops new migration actions only: nothing is cancelled,
powered off, deleted, or rolled back — in-flight relocation and VMs are left untouched.

Without completion evidence tied to the current spec, the finalizer
holds the object in a terminating state so the execution record survives. The `Accepted`
condition is set to `False` with reason `DeletionBlocked` and a warning event explains the
retention.

The finalizer is released (and the record actually removed) only when either:

1. the migration has `Ready=True`, `completionTime`, and `completionSpecHash` matching its
   current spec. The hash is lowercase hexadecimal SHA-256 of Go `encoding/json.Marshal` of
   the typed spec, recorded atomically when a current-generation reconcile establishes
   completion. This permits deletion's metadata-only generation increment, but not a changed
   spec. A timestamp alone or historical Ready condition is insufficient; or
2. an administrator explicitly completes the handoff by setting the annotation
   `migration.openshift.io/allow-deletion: "true"` (any other value is ignored).

Legacy completed records without `completionSpecHash` are retained conservatively and need
administrator handoff; the operator does not infer missing evidence during deletion.

Execution permission is read uncached before each workflow handler and new mutation, including
loop iterations and retries. There is an unavoidable narrow race between the final permission
check and submitting a request to another API: Kubernetes and vCenter cannot atomically check
the migration and accept that request. Already-submitted operations are not cancelled and may
continue through other controllers (including MachineSet and control-plane rollouts).

After deletion the operator does not run readiness/progress checks to observe unfinished work
to completion. Even if external work later finishes, the retained record may require an
administrator to verify the outcome and explicitly authorize the handoff above. Deletion also
stops new probe VM cleanup requests; any remaining probes must be handled during that handoff.

## StorageWorkloadMigration Lifecycle

When `migrateStorage` is `true`, storage planning writes one `StorageWorkloadMigration`
named `vcf-storage-<first 8 characters of the migration UID>` in each workload namespace
that has vSphere volumes. These objects carry the label
`migration.openshift.io/migration-uid` and cannot be owned by the namespaced migration, so
the operator removes planning-phase objects itself:

- when a namespace no longer has planned volumes;
- when `migrateStorage` is turned off before the migration starts;
- when they were written by an earlier migration object with a different UID; and
- when the migration record is released on deletion (see above).

A failure to resolve consumers or write the plan for one namespace, for example because the
namespace is terminating, becomes a plan blocker (`ConsumerResolutionFailed`,
`NamespaceTerminating`, or `StoragePlanWriteFailed`) and the remaining namespaces are still
planned. Generic ephemeral volumes are not planned because they are recreated with their Pod.

### VSpherePlatformFailureDomainSpec (from openshift/api configv1)

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `name` | `string` | Yes | Unique failure domain name (1-256 chars) |
| `region` | `string` | Yes | Region tag name, category `openshift-region` (1-80 chars). Reused as-is if the target datacenter already carries an `openshift-region` tag. |
| `zone` | `string` | Yes | Zone tag name, category `openshift-zone` (1-80 chars). Reused as-is if the target cluster already carries an `openshift-zone` tag. |
| `server` | `string` | Yes | Target vCenter FQDN (1-255 chars) |
| `topology.datacenter` | `string` | Yes | Datacenter name (max 80 chars) |
| `topology.computeCluster` | `string` | Yes | Path: `/<dc>/host/<cluster>` |
| `topology.datastore` | `string` | Yes | Path: `/<dc>/datastore/<ds>` |
| `topology.networks` | `[]string` | Yes (min 1) | Port group network names |
| `topology.resourcePool` | `string` | No | Path: `/<dc>/host/<cluster>/Resources/<pool>` |
| `topology.folder` | `string` | No | Path: `/<dc>/vm/<folder>` |
| `topology.template` | `string` | Yes | Existing VM/template inventory path on the target vCenter; required for every failure domain in this release, including VMotion |

## Status

| Field | Type | Description |
|-------|------|-------------|
| `conditions` | `[]metav1.Condition` | Ordered migration phase conditions |
| `failureDomainMappings` | `[]FailureDomainMapping` | Effective source-to-destination failure domain mapping, resolved at preflight and replaced by each preflight run until `startTime` is set, then write-once; it drives every later phase |
| `workerMachineSetNames` | `[]string` | Append-only inventory of destination worker MachineSet names (max 256), used to require the replacements after the source MachineSets are deleted |
| `startTime` | `*metav1.Time` | When the first disruptive condition started, after planning passed in `Running` |
| `completionTime` | `*metav1.Time` | When migration reached `Ready` |
| `nodeMigration` | `NodeMigrationStatus` | Per-node move progress. Nil when using MachineSet/CPMS replacement. |

### Condition Types (in order)

| Type | Description |
|------|-------------|
| `Accepted` | Admission gate: `True` for the singleton instance (`openshift-vcf-migration/cluster`), `False` for unsupported object names or namespaces, and `False` with `DeletionBlocked` while deletion is retained |
| `InfrastructurePrepared` | Preflight checks passed, migration path validated |
| `StoragePlanned` | Storage inventory and target resolution have no blockers; `True` with reason `NotConfigured` when `migrateStorage` is `false` |
| `DestinationInitialized` | Target vCenter folders and topology tags created |
| `MultiSiteConfigured` | Cluster recognizes both vCenters |
| `WorkloadMigrated` | Workers created on target, control plane rolled out, source scaled to 0 |
| `SourceCleaned` | Source vCenter fully detached |
| `Ready` | Migration complete, all operators healthy |

### Condition Reasons

`Progressing`, `Completed`, `Failed`, `Paused`, `UnsupportedName`, `UnsupportedNamespace`, `DeletionBlocked`, `MappingRejected`, `Planning`, `PlanComplete`, `PlanBlocked`, `PlanningAfterStart`, `NotConfigured`, `StorageExecutionUnsupported`

`Paused` is applied to the `Ready` condition while `spec.state` is `Paused` (message explains how to resume); it is cleared and replaced with `Progressing` when the migration is resumed.

`PlanningAfterStart` is applied to `Ready` when `spec.state` is set to `Planning` or `Pending` after the migration has started, including after completion.

`StorageExecutionUnsupported` is applied to `Ready` when `migrateStorage` is `true` and the workflow reaches the first disruptive condition, because storage migration execution is not implemented yet.

## Print Columns

```text
NAME    STATE     READY   AGE
sample  Running   True    5m
```
