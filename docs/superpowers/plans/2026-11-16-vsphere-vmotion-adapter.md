# vSphere VMotion Adapter Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Implement PR 4's native vSphere backend without enabling controller VMotion execution.

**Architecture:** Implement the existing `VMotionBackend` contract using govmomi v0.56.2 and existing scoped sessions/inventory helpers. Resolve credentials through an injected context-aware Params resolver; never persist credentials or raw SDK output in migration status. Keep ambiguous mutations non-replayable and qualification limitations explicit.

**Tech Stack:** Go, govmomi v0.56.2, govmomi simulator, standard testing.

**Spec:** `docs/plans/upi-cross-vcenter-vmotion-design.md` sections on feasibility, authorization, operation execution and G2; PR 4 in `2026-10-21-upi-cross-vcenter-vmotion.md` in this directory. Approved scope: existing backend, minimal verified session corrections, no orchestration changes.

## Global Constraints

- No controller workflow enablement, hard power-off, automatic source recovery, or new dependencies.
- Use frozen vCenter/datacenter/UUID/placement, never an arbitrary first inventory match.
- CheckRelocate request/task success alone is not compatibility evidence; omit testType to request all checks.
- Ordinary mutation errors mean definite rejection; uncertain transport outcomes return `VMotionSubmissionUnknown`.
- Honor cancellation before external mutation, including after internal waits; never replay ambiguous requests.
- Simulator evidence does not qualify real cross-vCenter compatibility, action rights, or release combinations.
- No remote writes or pushes.

## Review Focus

- Credential rotation and TLS tightening must not reuse an incompatible cached session (Task 1).
- Duplicate VM UUIDs, wrong object types, or placement from another datacenter must fail closed (Task 2).
- Empty, unknown, or fatal native findings must not become a feasibility pass (Task 3).
- Connection loss after sending a mutation must not trigger duplicate submission (Task 4).
- Task IDs and power observations must remain bound to expected vCenter and unique VM (Task 4).

### Task 1: Correct session reuse boundaries

**Files:** `internal/vsphere/session.go`, `internal/vsphere/session_test.go`, `internal/vsphere/session_gaps_test.go`.

**Interfaces:** Preserve `GetOrCreate(ctx context.Context, p Params) (*Session, error)` and `ClearSessions(ctx context.Context)`.

- [ ] Add failing tests for password rotation, TLS-policy changes, unchanged-Params reuse and cache cleanup. Assert changed password or Insecure cannot return the old session; avoid plaintext password cache keys.
- [ ] Run `go test ./internal/vsphere -run 'Test.*Session|Test.*Cache' -count=1`; confirm regression tests fail.
- [ ] Audit cache callers and lifecycle; implement smallest correction preserving existing public API. Document disposal of superseded sessions without closing sessions still used by concurrent callers.
- [ ] Run package tests, including race detector for cache tests; commit tested correction.

### Task 2: Scoped backend and placement/identity resolution

**Files:** create `internal/vsphere/vmotion.go`, `internal/vsphere/vmotion_test.go`; reuse `list.go`, `vmotion_contract.go`.

**Interfaces:** `NewVMotionBackend(resolve func(context.Context, string, string) (Params, error)) VMotionBackend`; backend implements all existing contract methods. Resolver receives vCenter/datacenter; credentials remain internal. `ObserveTask`, whose contract lacks datacenter, must resolve session using owner vCenter without inventing task-global identity.

- [ ] Add simulator tests for unique BIOS UUID selection, absent/duplicate VM, selected datacenter scope, exact pool/datastore/network resolution, wrong object type and cross-datacenter placement. Assert errors before mutations.
- [ ] Run `go test ./internal/vsphere -run TestVMotion -count=1`; confirm new tests fail.
- [ ] Implement backend constructor and scoped helpers; reuse `ListVMotionVMInventory`. Resolve pool/datastore/network references with correct managed-object types; leave host unspecified for DRS. Reject resolver/server scope mismatch.
- [ ] Run tests; commit scoped resolution and observation foundation.

### Task 3: Native feasibility and authorization

**Files:** `internal/vsphere/vmotion.go`, `internal/vsphere/vmotion_test.go`; create `docs/dev/vmotion-adapter.md`.

**Interfaces:** Existing `CheckRelocate(context.Context, string, string, string, VMotionPlacement) (VMotionCheckResult, error)` plus internal authorization helpers reused by mutations.

- [ ] Inspect pinned govmomi generated API/types and transport implementation. Record exact native result types, cross-vCenter service-locator/trust requirements and action/entity privilege requirements, distinguishing System.View from actual operation rights. Use authoritative API documentation where SDK comments are insufficient.
- [ ] Add tests for successful task with fatal findings, warnings only, empty/uninterpretable findings, native task failure and missing action privileges. Assert warning preservation and fail-closed unknown semantics; do not assume undocumented empty results are a pass.
- [ ] Run tests and confirm failures.
- [ ] Implement CheckRelocate_Task for exact frozen relocation specification with testType omitted. Interpret each native result; sanitize/bound findings. Check applicable source/destination privileges on resolved entities; fail closed where rights/trust evidence cannot be established.
- [ ] Run package tests; document proven behavior versus outstanding G2 qualification and commit.

### Task 4: Mutations, observation and non-replay audit

**Files:** `internal/vsphere/vmotion.go`, `internal/vsphere/vmotion_test.go`, `docs/dev/vmotion-adapter.md`; contract comments only if required for clarified guarantees.

**Interfaces:** Existing `ShutdownGuest`, `Relocate`, `PowerOn`, `InspectVM` and `ObserveTask` methods in `VMotionBackend`.

- [ ] Add tests for graceful shutdown only, destination normal power-on, frozen relocation specification, owner-scoped task references, task success/failure/running/missing, cancellation before submission, and response loss after request dispatch. Count mutating requests and assert at most one; ambiguous outcomes must be Unknown, never ordinary rejection.
- [ ] Run tests and confirm failures.
- [ ] Audit govmomi SOAP/session/transport retry behavior. Implement operations with no automatic mutating replay, per-action authorization, context checks immediately before dispatch, and explicit uncertainty on ambiguous failures. Use task references returned by owning vCenter; never infer inactivity from task absence.
- [ ] Run `go test ./internal/vsphere -count=1` and `go test -race ./internal/vsphere -count=1`. Document exact SDK evidence and gaps requiring live vCenter qualification; commit.

### Task 5: Whole-branch validation

- [ ] Check implementation against every PR 4 checklist item and G2 dependency. Identify any remaining release qualification blockers without labeling incomplete implementation complete.
- [ ] Run `KUBEBUILDER_ASSETS="$PWD/bin/k8s/1.35.0-linux-amd64" go test ./internal/controller ./internal/vsphere ./api/v1alpha1 -count=1`.
- [ ] Run `make lint`, `go build -o /tmp/vcf-migration-operator-pr4 ./cmd/main.go`, and `git diff --check`.
- [ ] Review whole diff, verify no production submission/recovery enablement, report results and qualification gaps. Do not push.

## Execution record

- Continued on `SPLAT-2704-vsphere-adapter`, preserving unmerged prerequisite commits and existing session-cache fixes.
- User explicitly prohibited running tests; all RED/GREEN, simulator and race execution steps remain unperformed. Tests were authored and typechecked by lint only.
- Added native backend, scoped placement and UUID resolution, native check interpretation, entity privilege checks, verified cross-vCenter service locator, graceful shutdown, relocation, normal power-on and owner-scoped task observation.
- Dedicated mutation SOAP client rejects redirects and removes transport replay hints. Every post-dispatch error conservatively becomes Unknown, including SOAP faults.
- Added simulator/unit/HTTP transport tests; denied-rights and complete task-state/operation integration coverage remains outstanding. No runtime results claimed.
- Static author review: no production constructor call, no controller workflow enablement, no schema/RBAC/dependency changes. Native result hosts are checked against destination pool ownership. Same-vCenter cross-datacenter and encrypted relocation fail closed pending qualification.
- `make lint`: PASS (0 issues). `go build -o /tmp/vcf-migration-operator-pr4 ./cmd/main.go`: PASS. `git diff --check`: PASS.
- Ruling: normal `PowerOnVM_Task` returns the directly observable VM task and does not request extra DRS operations. Its deprecated vCenter usage requires live release qualification before Cold enablement; no qualification claimed.
- No independent reviewer dispatched; review was author self-review. No pushes. See `docs/dev/vmotion-adapter.md` for release blockers and SDK evidence.
