# Shared preparation and operator availability (PR 5)

Target live-lab range: OCP 4.20–5.1. This is a qualification target, not verified
support. VMotion remains planning-only: this change does not wire the native
backend, drain Nodes, submit VM actions, or enable source cleanup through public
dispatch. PR 6 now consumes these primitives in its private Hot worker workflow;
see `hot-worker-workflow.md`. Production dispatch remains planning-only.

## Preparation checkpoints

The existing `ensureMultiSiteConfigured` path still adds destination credentials,
vCenter/failure-domain entries and cloud-provider configuration while preserving
source entries. After those writes, it snapshots affected MCO/vSphere pod names
and UIDs and persists `migration.openshift.io/consumer-reload` on the migration
before deleting any pods. Missing MCO matches block checkpoint persistence;
legacy checkpoints lacking MCO evidence are refreshed rather than trusted solely
because their configuration revision matches.

The checkpoint revision hashes the vSphere Infrastructure spec, ConfigMap identity
and resourceVersion, both credential Secret identities/resourceVersions and the
requested failure domains. It does not contain credential values. A changed
revision invalidates the checkpoint; a readiness retry with the same revision
uses the existing snapshot without rewriting configuration or deleting new pods.
Infrastructure status-only updates do not invalidate the revision.

Deletion uses original UID preconditions and current execution permission. Deleted
or replaced UIDs are never submitted again. Deletion/API errors are returned;
replacement termination is observed before readiness. MCO replacement readiness
requires the original number of Ready, nonterminating MCO instances. vSphere
readiness now requires nonzero CCM, CCM-operator and kube-controller-manager
consumer groups; CCM label variants are alternatives, not separate requirements.
A terminating Ready pod does not count as Ready.

The annotation contains only bounded configuration identity and original consumer
pod references. A referenced existing pod must still match a known consumer
namespace/selector before deletion. Concurrent migration UID/generation changes or
metadata update conflicts prevent checkpoint persistence and hence deletion.

## Operator packaging and admission

Direct-install manifests and the generated OLM bundle configure:

- two operator replicas with existing leader election;
- required anti-affinity on `kubernetes.io/hostname`, matching operator labels;
- rolling updates with `maxSurge: 0`, `maxUnavailable: 1`, allowing updates with
  capacity on exactly two eligible Nodes;
- matching `policy/v1` PDB with `minAvailable: 1`.

No tolerations, node selectors or control-plane placement assumptions were added.
Two eligible Nodes are required to schedule both replicas. A PDB constrains normal
voluntary eviction, not Deployment-controlled rollout or involuntary failures.

`PodManager.CheckOperatorAvailability(namespace, deploymentName, plannedNode)` is
the admission primitive for PR 6. It requires two desired replicas, a current
matching PDB (permitting disruption whenever an operator replica is scheduled on
`plannedNode`; after eviction off `plannedNode`, a Ready off-node replica is
sufficient even if hostname anti-affinity holds the replacement Pending on a
two-worker cluster), and a nonterminating Ready/Running pod on a different Ready
Node. Pod → ReplicaSet → Deployment UID ownership is checked.
Missing resources block; API errors are returned. RBAC adds read-only ReplicaSet
and PDB access. The gate must be called immediately before disruption and does
not replace normal eviction/PDB enforcement. The private Hot worker workflow
calls it before cordon/drain and again before claim; no production selector calls
that workflow yet.

## Known gaps and live-lab boundary

The two previously deferred checks are now implemented:

1. Shared failure-domain validation rejects same-name configuration/topology
   mismatches before preparation writes, including on its configuration-present
   fast path. An identical existing entry remains valid and is not overwritten.
2. `CheckVSpherePodsReady` blocks missing required CCM, CCM-operator and KCM
   groups. Selector alternatives aggregate by namespace. Missing optional Machine
   API/storage/CSI groups do not alone block readiness; any discovered pod must
   still be Ready. This helper does not prove that absence is intentional:
   existing storage/preflight management-state checks remain required admission.

Required/optional discovery, selector coverage and reload behavior still need
qualification on each intended OCP version. Removed CSI is not made mandatory.

Additional qualifications before VM execution:

- Deleting a static-pod mirror is not evidence that its underlying process
  reloaded configuration. Qualify the owning-operator rollout procedure.
- Checkpoint UID replacement and Ready pods are a reload proxy, not proof of
  per-process effective configuration.
- Validate consumer label variants and intentional absence on the actual build.
- Exercise standby readiness, leader eviction/takeover and durable action resume
  without duplicate VM submission. PDB and anti-affinity alone do not prove this.
- Existing `MultiSiteConfigured=True` conditions do not automatically re-enter
  preparation on subsequent config drift. The private Hot worker workflow checks
  the current revision and replacement evidence on each admission and blocks
  drift after workflow preparation rather than repairing it during disruption.

The current VMotion path deliberately stays blocked from disruptive execution.
These changes support initial installation/availability checks in a disposable
lab, not an end-to-end migration test or a production-readiness claim.

## Validation record

Tests authored for checkpoint-before-delete ordering, UID-safe retry, unrelated
pod rejection, standby ownership/health and PDB refusal. Existing multisite test
fixtures were adapted to persisted checkpoints. **No Go tests or race tests were
run**, per user instruction.

Build/lint and packaging results are recorded in the implementation handoff.
`make bundle` uses the locally installed operator-sdk (v1.42.3); its generated
builder metadata reflects that version. Bundle validation reports existing
missing StorageWorkloadMigration example and minKubeVersion warnings.

Initial manual checks after an authorized lab deployment:

```sh
oc -n openshift-vcf-migration get deployment,pod,pdb -o wide
oc -n openshift-vcf-migration get pods -l app.kubernetes.io/name=vcf-migration-operator -o wide
```

Verify two Ready replicas on distinct Nodes and the matching PDB. Do not infer
that success authorizes VM relocation; orchestration and qualification gates
above remain outstanding.
