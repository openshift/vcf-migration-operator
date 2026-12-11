# Migration admission validation hardening

## Goal and independent PR

Reject invalid migration spec updates at admission, with a useful error returned
to the caller. Require successful planning of the actual configuration before
starting storage migration.

This work can start from `main` at `b512bc6ce`. It needs the existing `Planning`
state, `InfrastructurePrepared` and `StoragePlanned` conditions, and
`status.startTime`. It does not depend on target worker preparation, CSI rollout
checks, VolumeCopy, precopy, or `status.storageMigrationSelected` from
[target preparation and precopy](../csi-migration-plan/02-target-preparation-and-precopy.md).
The admission PR can merge first; rebase the storage execution branch afterward.

## Intended API rules

### Before execution starts

1. Create storage-enabled migrations in `Pending` or `Planning`.
2. Change `spec.migrateStorage` in either direction only while
   `status.startTime` is unset and both the previous and requested states are
   `Pending` or `Planning`. Retaining `true` while starting is allowed.
3. Edit storage strategy, class mappings, destinations, and other migration
   configuration before starting. Changes invalidate previously observed
   planning conditions through `metadata.generation`.
4. To start storage migration, change only `spec.state` from `Planning` to
   `Running`. Both `InfrastructurePrepared` and `StoragePlanned` must be `True`
   with reason `Completed` for the old object's current generation.
5. Reject a combined configuration edit and transition to `Running`, even
   when the old configuration has a successful plan. Reject creating directly
   in `Running` with storage enabled.

Compare condition `observedGeneration` with **oldObject.metadata.generation**.
The accepted state change increments the new object's generation, so comparing
with the new generation would reject every valid start. Read conditions from
`oldObject`, not status supplied in the request.

### After execution starts

1. Freeze migration configuration, including both directions of the storage
   opt-in and migration engine selection. A legacy migration with a nonempty
   failure-domain mapping that already drifted can restore the recorded pairs.
2. Allow `Running` to `Paused` and `Paused` to `Running`; reject transitions to
   `Pending` or `Planning`.
3. Preserve metadata edits, finalizer handling, deletion, and status updates.
4. Preserve the VMotion action-bound `spec.nodeMigration.recoveryRequest` API.
   It is an operational request, not migration configuration. Explicitly exempt
   it from configuration immutability and retain its existing runtime checks.
5. Do not require live `StoragePlanned=True` on every update or on resuming an
   already-started migration. Live blockers are controller observations and
   must remain reportable.

## Implementation steps

### 1. Admission planning gate (implemented in this branch)

- Add `config/admission` with a `ValidatingAdmissionPolicy` and its `Deny`
  binding, using `admissionregistration.k8s.io/v1` (Kubernetes 1.30+).
- Match only parent VCFM CREATE/UPDATE requests, not `/status`, DELETE,
  unrelated resources, or non-storage workflows.
- Gate initial entry to `Running` and spec edits while still waiting in
  `Running` with no start time. Let metadata-only writes through.
- Require the three conditions above: prior `Planning`, fresh completed
  planning, and unchanged configuration.
- Use map comparison in both directions for the spec excluding `state`, so
  additions and removals cannot bypass validation.
- Include the policy in `config/install`, alongside the namespaced
  `config/default` overlay. Keep these cluster-scoped resources outside that
  overlay because the pinned Kustomize does not recognize their scope.
- Document OLM delivery explicitly: the pinned Operator SDK v1.42.0 rejects VAPs
  and bindings in registry+v1 bundles. OLM users apply `config/admission`
  separately; `config/manifests` continues to consume `config/default`.
- Test real API admission using envtest and the checked-in policy manifests.

This gate deliberately does not depend on `StoragePlanningAccepted`, which the
storage execution branch records after entering `Running`.

### 2. Tighten the CRD transition rules (implemented in this branch)

Creation uses `optionalOldSelf`, GA with CRD validation ratcheting in
Kubernetes 1.33 and beta, enabled by default, in 1.30. CRD validation runs
before validating admission, so creation and storage edits that the CRD now
rejects return `Invalid` before the policy is evaluated. After start,
configuration is frozen, and `spec.nodeMigration.recoveryRequest` remains
editable. Reordering mappings is not a change because the list has map
semantics. A migration with a nonempty mapping that already drifted can restore
exactly the pairs in the stored `status.failureDomainMappings`. The controller
still tolerates a cleared mapping on objects admitted before this rule.

- Extend the existing root-level `migrateStorage` CEL transition rule to cover
  both enabling and disabling, with both old and new states restricted to
  `Pending` or `Planning` and the old start time unset.
- Add creation validation: a new storage-enabled migration must be `Pending`
  or `Planning`. A transition rule referencing `oldSelf` alone does not run on
  creation; use optional-old-self validation where supported, or cover creation
  explicitly in admission.
- Bring the existing storage configuration immutability rule from the storage
  branch into this PR if desired, rather than duplicating it when rebasing.
- Add post-start state-transition validation and configuration immutability,
  with the recovery-request exception described above. Enumerate the current
  configuration fields and add a test requiring every new spec field to have
  an explicit mutability decision.
- Regenerate the base and bundle CRDs; verify parity.

### 3. Evaluate controller simplification separately

- Identify checks solely handling updates now rejected at admission, and
  reduce those branches once all installation paths enforce the rules.
- Keep the atomic check of UID, deletion, current spec/state, and planning when
  recording the first start time. A pause or deletion can race with execution.
- Keep live storage inventory, CSI, destination, and external-object checks;
  admission only knows the last recorded observations.
- Keep compatibility for existing objects admitted before these rules, and
  make recovery possible by returning an unstarted object to `Planning`.
- Do not remove controller safeguards solely because the policy YAML exists:
  confirm source and OLM installation both enforce it.

## Test matrix

- CREATE: storage plus `Running` rejected, including supplied forged status;
  omitted state defaults to `Pending`; non-storage `Running` accepted.
- UPDATE: missing, false, unknown, or `NotConfigured` storage condition rejected;
  missing/failed infrastructure condition rejected.
- Freshness: plan A succeeds, spec changes to B, then `Running` rejected until
  the controller records successful conditions for B's generation.
- Combined update: changing destinations, credentials reference, opt-in,
  mappings, strategy, or node settings together with `Running` rejected.
  Cover adding and removing optional fields as well as changing values.
- Successful state-only start accepted; state-only server-side apply and merge
  patch follow the same validation.
- `/status` can publish new blockers while `Running`; metadata and finalizer
  writes remain allowed even when planning becomes false.
- Pause and resume after start accepted despite live blockers or older condition
  generations; unstarted paused objects must return to `Planning` before start.
- Further hardening: toggling storage in either direction after start rejected;
  resetting a started object to `Pending`/`Planning` rejected; VMotion recovery
  requests still accepted.
- Packaging: build source and OLM manifests; verify binding policy names after
  Kustomize prefixing, and verify policy availability before a user starts a
  migration.

## Compatibility and rollout

VAP is GA in Kubernetes 1.30. Verify the supported OpenShift release's API
availability and OLM packaging before release. Existing persisted objects are
not retroactively rejected. Users with an unstarted storage migration already
in `Running` can return to `Planning` and obtain a fresh plan.

Keep the runtime guards during rollout. Installation of policy resources and
their informer activation is not atomic with CRD/operator installation.
Admin access to `/status`, the policy, or its binding remains administrative
authority; this validation is for normal migration spec updates.

No cluster deployment is part of preparing or testing this PR.

## Validation of the admission gate

- All 108 API envtest specs and the API unit tests pass with Kubernetes
  1.35.0 and 1.30.3 (the first GA release series for VAP).
- The controller suite passes with Kubernetes 1.35.0 envtest.
- Kubernetes' schema-aware CEL checker reports no warnings against the
  OpenAPI schema published by the 1.35.0 envtest API server.
- `make lint` passes.
- Source installer rendering verifies one policy, one `Deny` binding, the
  matching policy reference, and no namespace on either cluster-scoped object.
- OLM manifest rendering excludes the unsupported policy kinds. Bundle
  generation and validation pass with the existing warnings about the missing
  SWM example and CSV minimum Kubernetes version.

## Review Items

- [x] **P1 — Preserve recovery for migrations already blocked by mapping drift.**
  In [`vmwarecloudfoundationmigration_types.go`](../../api/v1alpha1/vmwarecloudfoundationmigration_types.go),
  the post-start rule freezes the stored spec mappings even if they already
  differ from the recorded status mappings. That can leave upgraded migrations
  stuck at `MappingRejected`. Allow an existing nonempty, mismatched mapping to
  be corrected to exactly the recorded pairs, while preserving the rest of the
  configuration freeze. Add envtest coverage for accepting that repair and
  rejecting a different mapping.
- [x] **P1 — Document admission setup for OperatorHub and Operator SDK installs.**
  Link the CSV's “Before you begin” section and the
  [Operator SDK install guide](../user/install-with-operator-sdk.md) to the
  version-matched `config/admission` installation step. Regenerate the bundle
  CSV and document removal of the separately installed resources on uninstall.
  A successful bundle install alone can leave unplanned transitions to
  `Running` admissible.
- [x] **P2 — Fix schema-aware CEL type checking for the policy.**
  The key comprehensions in
  [`storage-planning-policy.yaml`](../../config/admission/storage-planning-policy.yaml)
  work during dynamic evaluation, but the typed checker treats the CRD spec as
  an object and flags iteration over it. Use explicit `dyn(...)` casts or an
  equivalent type-checkable comparison. Keep the tests for added and removed
  spec keys.
- [x] **P2 — Verify that admission enforcement is active after installation.**
  In the [OLM install guide](../user/install-with-olm.md#install-storage-planning-admission-validation),
  add a server-side dry-run `Planning` → `Running` patch against a disposable,
  unplanned storage migration. Require a `Forbidden` response from the named
  policy before proceeding, then delete the probe. Link the check from the
  [source install guide](../user/install-without-olm.md). The policy and binding
  can be visible through `oc get` before the API server enforces them.
- [x] **P2 — Test the prior-state requirement independently of plan freshness.**
  In [`admission_policy_test.go`](../../api/v1alpha1/admission_policy_test.go),
  publish both successful planning conditions at the new `Paused` generation
  before attempting a state-only start. Assert that the denial specifically
  requires the prior state to be `Planning`. This prevents stale conditions
  from masking a regression in the prior-state check.
