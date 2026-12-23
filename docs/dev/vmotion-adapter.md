# Native VMotion adapter

`internal/vsphere/vmotion.go` implements `VMotionBackend`. Construction does not
wire it into reconciliation or authorize submissions. The existing durable claim,
admission, drain, readiness and recovery contracts remain prerequisites.

## Credentials, trust and identity

`NewVMotionBackend` accepts a context-aware resolver of `(vCenter, datacenter)`
to `Params`. `ObserveTask` passes an empty datacenter; the resolver must return a
configured scope on the requested owning vCenter. Empty or mismatched scopes and
`Insecure=true` are rejected before opening a session. System trust roots must
include the vCenter certificate authorities. Existing session cache identity
includes password and TLS policy; superseded sessions survive until
`ClearSessions`, avoiding logout of concurrent users.

VM lookup retains duplicate BIOS UUID matches and requires exactly one match in
the selected datacenter. It rechecks UUID and reads power/host state before using
the resulting VM reference. Pool, datastore and network must resolve to exactly
the frozen absolute paths within the selected destination datacenter. One NIC
is supported. Host is deliberately omitted; no custom host selector is added.
Encrypted relocation and same-vCenter cross-datacenter relocation are explicitly
blocked pending their additional permission/placement qualification.

For cross-vCenter relocation, the specification includes the authenticated
destination instance UUID, root VM folder, endpoint, credentials and a SHA-256
thumbprint obtained from a separate system-root-verified TLS handshake. These
credentials remain local to the SOAP request, never in returned findings or
migration status. Do not enable SDK SOAP payload tracing for production
credentials; SDK-level debug tracing can expose request bodies.

## Native checks and rights

`CheckRelocate_Task` is submitted to the source provisioning checker with
`testType` omitted. Task success alone is insufficient. The pinned SDK's
`ArrayOfCheckResult` must be nonempty, contain matching VM identities and explicit
host references, and remain within bounded result/finding counts. Each returned
host is resolved on the destination and must belong to the target pool's owning
compute resource. Unknown result
types, absent identities and empty arrays fail closed. Nonempty, identity-bound
results without faults are clean evidence; warnings and fatal errors remain
separate findings. Raw native fault text is replaced with fixed descriptions to
avoid exposing secrets or unbounded SDK output.

Checks and relocation share the same specification builder and source/destination
authorization checks:

- source VM: `Resource.HotMigrate` when powered on, `Resource.ColdMigrate` when powered off;
- destination pool: `Resource.AssignVMToPool`;
- destination datastore: `Datastore.AllocateSpace`;
- destination network: `Network.Assign`;
- cross-vCenter destination VM folder: `VirtualMachine.Inventory.Register`.

Graceful shutdown separately checks `VirtualMachine.Interact.PowerOff` and
requires VMware Tools to be running (`guest.toolsRunningStatus ==
guestToolsRunning`); normal power-on checks `VirtualMachine.Interact.PowerOn` on
the actual registered VM. Before Cold shutdown begins, `CheckColdReadiness`
verifies `poweredOn`, `guestToolsRunning`, source `VirtualMachine.Interact.PowerOff`
and `Resource.ColdMigrate`, destination placement/trust/registration checks, and
destination folder `VirtualMachine.Interact.PowerOn` without running a
powered-on `CheckRelocate_Task`. The qualified `CheckRelocate_Task` runs only
after graceful shutdown observes `poweredOff`. Checking `System.View` alone is
never treated as mutation permission. The checker API does not receive migration
Hot/Cold intent, so orchestration must still establish all rights needed by its
chosen sequence before disruption.

## Mutation and observation semantics

- Shutdown uses only `ShutdownGuest` (requiring `guestToolsRunning`), never hard power-off.
- Power-on uses `PowerOnVM_Task` with no host override, only for a powered-off VM.
  Suspended VM resume is rejected. This API has deprecated vCenter usage;
  selected release/DRS behavior must be qualified on target vSphere releases.
  Note: CI/lab vCenter roles must grant Cold-migration privileges
  (`VirtualMachine.Interact.PowerOff`, `VirtualMachine.Interact.PowerOn`,
  `Resource.ColdMigrate`) to run live Cold VMotion tests.
- Relocation submits the frozen specification once.
- A dedicated SOAP service client shares authentication cookies and the existing
  verified transport, but bypasses higher-level SDK retry wrappers. Its transport
  removes `GetBody` and idempotency headers and rejects redirects. No session
  relogin-and-resubmit loop is installed.
- Context is checked after preflight waits; the HTTP request also carries context.
  Cancellation after dispatch never proves external inactivity.
- All post-dispatch errors, even SOAP faults, conservatively return submission
  `Unknown` without an ordinary retryable error. This can require intervention
  after a definitive rejection, but avoids misclassifying downstream uncertainty.
- Task-based acceptance requires a nonempty `Task` reference. Task IDs are scoped
  to their owning vCenter. Missing/unreadable tasks remain Unknown, never evidence
  of inactivity. Task failure details use a fixed, bounded description.

## Verification and release qualification

Tests are authored in `vmotion_test.go` for result parsing, fatal versus warning
findings, UUID uniqueness/absence, resolver scope/TLS rejection, cancellation,
placement paths, task acceptance and mutation response loss/redirect handling.
**They have not been executed**, per explicit user instruction. Lint typechecks
tests but is not runtime test evidence. No simulator or live-vCenter behavior is
claimed as proven by this implementation session.

Before workflow enablement, G2 still requires executed simulator/race coverage and
live qualification of cross-vCenter hostless placement, checker empty/optional
identity semantics, destination host-membership evidence on supported releases, certificate
thumbprint support, target registration/inheritance permissions, Cold boot behavior,
server-side retry semantics and supported source/target release combinations.
Additional end-to-end simulator coverage of denied rights, task states and full
relocation specifications is also outstanding. No automatic recovery or controller
execution is enabled by the adapter.

## API and SDK evidence

Pinned source: govmomi v0.56.2, vendored in this repository.

- `vim25/types/types.go`: `CheckRelocateRequestType`, `CheckResult`,
  `VirtualMachineRelocateSpec`, `ServiceLocator`.
- `vim25/soap/client.go`: `NewServiceClient` copies cookies; SOAP `RoundTrip`
  performs a POST through `http.Client.Do`. Adapter strips replay hints and
  rejects redirects on its dedicated service client.
- [RelocateVM_Task rights](https://developer.broadcom.com/xapis/virtual-infrastructure-json-api/latest/sdk/vim25/release/VirtualMachine/moId/RelocateVM_Task/post/).
- [ShutdownGuest rights](https://developer.broadcom.com/xapis/virtual-infrastructure-json-api/latest/sdk/vim25/release/VirtualMachine/moId/ShutdownGuest/post/).
- [vSphere 8 VirtualMachine API, including PowerOnVM_Task](https://dp-downloads.broadcom.com/api-content/apis/API_VMA_001/8.0/html/vim.VirtualMachine.html).
