package vsphere

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"strings"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"
)

type vmotionBackend struct {
	resolve func(context.Context, string, string) (Params, error)
}

// vmotionMutationTransport removes HTTP replay hints as well as SDK retries.
// Go's transport must not replay a POST after an ambiguous connection failure.
type vmotionMutationTransport struct {
	base http.RoundTripper
}

func (t vmotionMutationTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.GetBody = nil
	req.Header.Del("Idempotency-Key")
	req.Header.Del("X-Idempotency-Key")
	return t.base.RoundTrip(req)
}

func mutationClient(s *Session) *soap.Client {
	client := s.Client.NewServiceClient("/sdk", "vim25")
	client.Version = s.Client.Version
	client.Transport = vmotionMutationTransport{base: s.Client.DefaultTransport()}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client
}

// NewVMotionBackend constructs a native backend without enabling any controller
// workflow. For task observation, resolve receives an empty datacenter and must
// select a configured scope on the requested owning vCenter.
func NewVMotionBackend(resolve func(context.Context, string, string) (Params, error)) VMotionBackend {
	return &vmotionBackend{resolve: resolve}
}

func (b *vmotionBackend) session(ctx context.Context, vc, dc string) (*Session, Params, error) {
	if err := ctx.Err(); err != nil {
		return nil, Params{}, fmt.Errorf("resolving VMotion session: %w", err)
	}
	if b.resolve == nil || vc == "" {
		return nil, Params{}, fmt.Errorf("resolving VMotion session: missing resolver or vCenter")
	}
	p, err := b.resolve(ctx, vc, dc)
	if err != nil {
		// Resolver errors may contain credentials; do not propagate them to status.
		return nil, Params{}, fmt.Errorf("resolving VMotion credentials: resolver failed")
	}
	if !strings.EqualFold(SanitizeServer(p.Server), SanitizeServer(vc)) || p.Datacenter == "" || (dc != "" && p.Datacenter != dc) {
		return nil, Params{}, fmt.Errorf("resolving VMotion session: scope mismatch")
	}
	s, err := GetOrCreate(ctx, p)
	if err != nil {
		return nil, Params{}, fmt.Errorf("opening verified VMotion session: connection failed")
	}
	return s, p, nil
}

func (b *vmotionBackend) ListVMotionVMInventory(ctx context.Context, vc, dc string, fds []VMotionSourceFailureDomain, uuids []string) (VMotionInventory, error) {
	s, _, err := b.session(ctx, vc, dc)
	if err != nil {
		return VMotionInventory{}, err
	}
	return ListVMotionVMInventory(ctx, s, vc, fds, uuids)
}

func uniqueVM(ctx context.Context, s *Session, vc, uuid string) (*object.VirtualMachine, VMotionVM, error) {
	if uuid == "" {
		return nil, VMotionVM{}, fmt.Errorf("resolving VMotion VM: BIOS UUID is empty")
	}
	inventory, err := ListVMotionVMInventory(ctx, s, vc, nil, []string{uuid})
	if err != nil {
		return nil, VMotionVM{}, err
	}
	if len(inventory.VMs) != 1 {
		return nil, VMotionVM{}, fmt.Errorf("resolving VMotion VM: expected exactly one BIOS UUID match, got %d", len(inventory.VMs))
	}
	identity := inventory.VMs[0]
	vm, err := s.Finder.VirtualMachine(ctx, identity.InventoryPath)
	if err != nil {
		return nil, VMotionVM{}, fmt.Errorf("resolving unique VMotion VM: inventory lookup failed")
	}
	var observed mo.VirtualMachine
	if err := vm.Properties(ctx, vm.Reference(), []string{"config.uuid", "runtime.powerState", "runtime.host", "guest.toolsRunningStatus"}, &observed); err != nil {
		return nil, VMotionVM{}, fmt.Errorf("inspecting VMotion VM: property lookup failed")
	}
	if observed.Config == nil || !strings.EqualFold(observed.Config.Uuid, uuid) {
		return nil, VMotionVM{}, fmt.Errorf("inspecting VMotion VM: identity changed during lookup")
	}
	identity.PowerState = string(observed.Runtime.PowerState)
	if observed.Guest != nil {
		identity.GuestToolsRunningStatus = observed.Guest.ToolsRunningStatus
	}
	if observed.Runtime.Host != nil {
		identity.Host, err = find.InventoryPath(ctx, s.Client.Client, *observed.Runtime.Host)
		if err != nil {
			return nil, VMotionVM{}, fmt.Errorf("inspecting VMotion VM: host lookup failed")
		}
	}
	return vm, identity, nil
}

func (b *vmotionBackend) InspectVM(ctx context.Context, vc, dc, uuid string) (VMotionVM, error) {
	s, _, err := b.session(ctx, vc, dc)
	if err != nil {
		return VMotionVM{}, err
	}
	vm, identity, err := uniqueVM(ctx, s, vc, uuid)
	if err != nil {
		return VMotionVM{}, err
	}
	return observeVMotionPlacement(ctx, s, vc, vm, identity)
}

func observeVMotionPlacement(ctx context.Context, s *Session, vc string, vm *object.VirtualMachine, identity VMotionVM) (VMotionVM, error) {
	var properties mo.VirtualMachine
	if err := vm.Properties(ctx, vm.Reference(), []string{"config.uuid", "resourcePool", "datastore", "network", "runtime.host", "runtime.powerState", "guest.toolsRunningStatus"}, &properties); err != nil {
		return VMotionVM{}, fmt.Errorf("observing VMotion placement: property lookup failed")
	}
	if properties.Config == nil || !strings.EqualFold(properties.Config.Uuid, identity.BIOSUUID) || properties.ResourcePool == nil || properties.Runtime.Host == nil {
		return VMotionVM{}, fmt.Errorf("observing VMotion placement: identity, pool or host evidence unavailable")
	}
	scoped := func(ref types.ManagedObjectReference) VMotionManagedObjectReference {
		return VMotionManagedObjectReference{VCenter: vc, Datacenter: s.Datacenter, Type: ref.Type, Value: ref.Value}
	}
	pool := object.NewResourcePool(s.Client.Client, *properties.ResourcePool)
	owner, err := pool.Owner(ctx)
	if err != nil {
		return VMotionVM{}, fmt.Errorf("observing VMotion placement: pool ownership unavailable")
	}
	identity.ResourcePoolRef = scoped(*properties.ResourcePool)
	identity.ResourcePoolOwner = scoped(owner.Reference())
	identity.ResourcePoolPath, err = find.InventoryPath(ctx, s.Client.Client, *properties.ResourcePool)
	if err != nil {
		return VMotionVM{}, fmt.Errorf("observing VMotion placement: pool path unavailable")
	}
	host := object.NewHostSystem(s.Client.Client, *properties.Runtime.Host)
	var hostProperties mo.HostSystem
	if err := host.Properties(ctx, host.Reference(), []string{"parent"}, &hostProperties); err != nil || hostProperties.Parent == nil {
		return VMotionVM{}, fmt.Errorf("observing VMotion placement: host ownership unavailable")
	}
	identity.HostComputeResourceRef = scoped(*hostProperties.Parent)
	identity.Host, err = find.InventoryPath(ctx, s.Client.Client, host.Reference())
	if err != nil {
		return VMotionVM{}, fmt.Errorf("observing VMotion placement: host path unavailable")
	}
	identity.PowerState = string(properties.Runtime.PowerState)
	if properties.Guest != nil {
		identity.GuestToolsRunningStatus = properties.Guest.ToolsRunningStatus
	}
	for _, group := range []struct {
		references []types.ManagedObjectReference
		paths      *[]string
	}{
		{properties.Datastore, &identity.DatastorePaths}, {properties.Network, &identity.NetworkPaths},
	} {
		*group.paths = nil
		for _, reference := range group.references {
			path, err := find.InventoryPath(ctx, s.Client.Client, reference)
			if err != nil {
				return VMotionVM{}, fmt.Errorf("observing VMotion placement: datastore or network path unavailable")
			}
			*group.paths = append(*group.paths, path)
		}
	}
	return identity, nil
}

func requireVMotionPrivileges(ctx context.Context, s *Session, ref types.ManagedObjectReference, privileges ...string) error {
	user, err := s.Client.SessionManager.UserSession(ctx)
	if err != nil || user == nil {
		return fmt.Errorf("checking VMotion privileges: authenticated session unavailable")
	}
	granted, err := object.NewAuthorizationManager(s.Client.Client).HasPrivilegeOnEntity(ctx, ref, user.Key, privileges)
	if err != nil || len(granted) != len(privileges) {
		return fmt.Errorf("checking VMotion privileges: authorization evidence unavailable")
	}
	for i, ok := range granted {
		if !ok {
			return fmt.Errorf("checking VMotion privileges: missing %s on %s", privileges[i], ref.Type)
		}
	}
	return nil
}

// exactPlacementPath rejects finder wildcard/relative-path expansion and paths
// outside the selected datacenter, even when Finder accepts an absolute path.
func exactPlacementPath(configured, resolved, prefix string) bool {
	return configured == resolved && strings.HasPrefix(resolved, prefix) && !strings.ContainsAny(configured, "*?[]")
}

func relocationSpec(ctx context.Context, source, target *Session, p Params, vm *object.VirtualMachine, biosUUID string, placement VMotionPlacement) (types.VirtualMachineRelocateSpec, error) {
	var spec types.VirtualMachineRelocateSpec
	var configuration mo.VirtualMachine
	if err := vm.Properties(ctx, vm.Reference(), []string{"config.uuid", "config.keyId", "parent"}, &configuration); err != nil || configuration.Config == nil {
		return spec, fmt.Errorf("building relocation specification: encryption evidence unavailable")
	}
	if !strings.EqualFold(configuration.Config.Uuid, biosUUID) || biosUUID == "" {
		return spec, fmt.Errorf("building relocation specification: BIOS UUID changed")
	}
	if configuration.Config.KeyId != nil {
		return spec, fmt.Errorf("building relocation specification: encrypted VM relocation is not qualified")
	}
	dc, err := target.Finder.Datacenter(ctx, target.Datacenter)
	if err != nil {
		return spec, fmt.Errorf("resolving relocation datacenter: lookup failed")
	}
	pool, err := target.Finder.ResourcePool(ctx, placement.ResourcePool)
	if err != nil || !exactPlacementPath(placement.ResourcePool, pool.InventoryPath, dc.InventoryPath+"/host/") {
		return spec, fmt.Errorf("resolving relocation pool: exact scoped resource pool required")
	}
	ds, err := target.Finder.Datastore(ctx, placement.Datastore)
	if err != nil || !exactPlacementPath(placement.Datastore, ds.InventoryPath, dc.InventoryPath+"/datastore/") {
		return spec, fmt.Errorf("resolving relocation datastore: exact scoped datastore required")
	}
	network, err := target.Finder.Network(ctx, placement.Network)
	if err != nil {
		return spec, fmt.Errorf("resolving relocation network: lookup failed")
	}
	networkPath, err := find.InventoryPath(ctx, target.Client.Client, network.Reference())
	if err != nil || !exactPlacementPath(placement.Network, networkPath, dc.InventoryPath+"/network/") {
		return spec, fmt.Errorf("resolving relocation network: exact scoped network required")
	}
	for _, check := range []struct {
		ref       types.ManagedObjectReference
		privilege string
	}{
		{pool.Reference(), "Resource.AssignVMToPool"},
		{ds.Reference(), "Datastore.AllocateSpace"},
		{network.Reference(), "Network.Assign"},
	} {
		if err := requireVMotionPrivileges(ctx, target, check.ref, check.privilege); err != nil {
			return spec, err
		}
	}
	poolRef, dsRef := pool.Reference(), ds.Reference()
	spec.Pool, spec.Datastore = &poolRef, &dsRef
	devices, err := vm.Device(ctx)
	if err != nil {
		return spec, fmt.Errorf("building relocation specification: device lookup failed")
	}
	cards := devices.SelectByType((*types.VirtualEthernetCard)(nil))
	if len(cards) != 1 {
		return spec, fmt.Errorf("building relocation specification: exactly one network adapter required")
	}
	backing, err := network.EthernetCardBackingInfo(ctx)
	if err != nil {
		return spec, fmt.Errorf("building relocation specification: network backing unavailable")
	}
	card := cards[0].(types.BaseVirtualEthernetCard).GetVirtualEthernetCard()
	card.Backing = backing
	spec.DeviceChange = []types.BaseVirtualDeviceConfigSpec{&types.VirtualDeviceConfigSpec{
		Operation: types.VirtualDeviceConfigSpecOperationEdit, Device: cards[0],
	}}
	sourceID := source.Client.ServiceContent.About.InstanceUuid
	targetID := target.Client.ServiceContent.About.InstanceUuid
	if sourceID == "" || targetID == "" {
		return spec, fmt.Errorf("building relocation specification: vCenter identity unavailable")
	}
	if sourceID == targetID && source.Datacenter != target.Datacenter {
		return spec, fmt.Errorf("building relocation specification: same-vCenter cross-datacenter relocation is not qualified")
	}
	if sourceID == targetID {
		if configuration.Parent == nil || configuration.Parent.Type != "Folder" {
			return spec, fmt.Errorf("building relocation specification: source VM folder unavailable")
		}
		spec.Folder = configuration.Parent
	}
	if sourceID != targetID {
		folder, service, err := crossVCenterLocator(ctx, target, dc, p, placement.Folder)
		if err != nil {
			return spec, err
		}
		spec.Service = service
		spec.Folder = &folder
	}
	return spec, nil
}

func crossVCenterLocator(ctx context.Context, target *Session, dc *object.Datacenter, p Params, folderPath string) (types.ManagedObjectReference, *types.ServiceLocator, error) {
	folders, err := dc.Folders(ctx)
	if err != nil {
		return types.ManagedObjectReference{}, nil, fmt.Errorf("building cross-vCenter specification: VM folder unavailable")
	}
	folder := folders.VmFolder.Reference()
	if folderPath != "" {
		targetFolder, err := target.Finder.Folder(ctx, folderPath)
		if err != nil || !exactPlacementPath(folderPath, targetFolder.InventoryPath, dc.InventoryPath+"/vm/") {
			return types.ManagedObjectReference{}, nil, fmt.Errorf("building cross-vCenter specification: exact scoped VM folder required")
		}
		folder = targetFolder.Reference()
	}
	if err := requireVMotionPrivileges(ctx, target, folder, "VirtualMachine.Inventory.Register"); err != nil {
		return types.ManagedObjectReference{}, nil, err
	}
	thumbprint, err := verifiedVMotionThumbprint(ctx, target, p.Insecure)
	if err != nil {
		return types.ManagedObjectReference{}, nil, err
	}
	service := &types.ServiceLocator{
		InstanceUuid: target.Client.ServiceContent.About.InstanceUuid,
		Url:          target.Client.URL().String(), SslThumbprint: thumbprint,
		Credential: &types.ServiceLocatorNamePassword{Username: p.Username, Password: p.Password},
	}
	return folder, service, nil
}

// verifiedVMotionThumbprint retrieves the destination leaf certificate SHA-256
// thumbprint for cross-vCenter ServiceLocator pinning. When insecure is false,
// system trust is verified; when insecure is true, it matches the operator-wide
// TLS policy (util.GetVSphereSession).
func verifiedVMotionThumbprint(ctx context.Context, target *Session, insecure bool) (string, error) {
	endpoint := target.Client.URL()
	address := endpoint.Host
	if endpoint.Port() == "" {
		address = net.JoinHostPort(endpoint.Hostname(), "443")
	}
	// #nosec G402 -- matches caller-configured Params.Insecure policy (same as soap.NewClient)
	dialer := tls.Dialer{Config: &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: insecure}}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return "", fmt.Errorf("verifying relocation destination certificate: TLS handshake failed")
	}
	defer func() { _ = conn.Close() }()
	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		return "", fmt.Errorf("verifying relocation destination certificate: TLS connection unavailable")
	}
	certificates := tlsConn.ConnectionState().PeerCertificates
	if len(certificates) == 0 {
		return "", fmt.Errorf("verifying relocation destination certificate: peer certificate unavailable")
	}
	return soap.ThumbprintSHA256(certificates[0]), nil
}

// relocationPrivilegeForPowerState maps the source VM power state to the single
// vSphere relocation privilege the migration needs: HotMigrate for a powered-on
// VM, ColdMigrate for a powered-off one. Cold VMotion boot privileges are a
// separate CI setup concern, not checked here.
func relocationPrivilegeForPowerState(powerState string) (string, error) {
	switch powerState {
	case string(types.VirtualMachinePowerStatePoweredOn):
		return "Resource.HotMigrate", nil
	case string(types.VirtualMachinePowerStatePoweredOff):
		return "Resource.ColdMigrate", nil
	default:
		return "", fmt.Errorf("preparing relocation: unsupported VM power state")
	}
}

func (b *vmotionBackend) relocation(ctx context.Context, vc, dc, uuid string, placement VMotionPlacement) (*Session, *object.VirtualMachine, types.VirtualMachineRelocateSpec, error) {
	var spec types.VirtualMachineRelocateSpec
	s, _, err := b.session(ctx, vc, dc)
	if err != nil {
		return nil, nil, spec, err
	}
	vm, identity, err := uniqueVM(ctx, s, vc, uuid)
	if err != nil {
		return nil, nil, spec, err
	}
	privilege, err := relocationPrivilegeForPowerState(identity.PowerState)
	if err != nil {
		return nil, nil, spec, err
	}
	if err := requireVMotionPrivileges(ctx, s, vm.Reference(), privilege); err != nil {
		return nil, nil, spec, err
	}
	target, p, err := b.session(ctx, placement.VCenter, placement.Datacenter)
	if err != nil {
		return nil, nil, spec, err
	}
	spec, err = relocationSpec(ctx, s, target, p, vm, uuid, placement)
	return s, vm, spec, err
}

func (b *vmotionBackend) CheckColdReadiness(ctx context.Context, vc, dc, uuid string, placement VMotionPlacement) error {
	s, _, err := b.session(ctx, vc, dc)
	if err != nil {
		return err
	}
	vm, identity, err := uniqueVM(ctx, s, vc, uuid)
	if err != nil {
		return err
	}
	if identity.PowerState != string(types.VirtualMachinePowerStatePoweredOn) {
		return fmt.Errorf("checking Cold VMotion readiness: source VM is not powered on")
	}
	if identity.GuestToolsRunningStatus != string(types.VirtualMachineToolsRunningStatusGuestToolsRunning) {
		return fmt.Errorf("checking Cold VMotion readiness: VMware Tools are not running for graceful shutdown")
	}
	if err := requireVMotionPrivileges(ctx, s, vm.Reference(), "VirtualMachine.Interact.PowerOff", "Resource.ColdMigrate"); err != nil {
		return err
	}
	target, p, err := b.session(ctx, placement.VCenter, placement.Datacenter)
	if err != nil {
		return err
	}
	spec, err := relocationSpec(ctx, s, target, p, vm, uuid, placement)
	if err != nil {
		return err
	}
	if spec.Folder == nil {
		return fmt.Errorf("checking Cold VMotion readiness: destination folder reference missing")
	}
	if err := requireVMotionPrivileges(ctx, target, *spec.Folder, "VirtualMachine.Interact.PowerOn"); err != nil {
		return err
	}
	return nil
}

func (b *vmotionBackend) CheckRelocate(ctx context.Context, vc, dc, uuid string, placement VMotionPlacement) (VMotionCheckResult, error) {
	s, vm, spec, err := b.relocation(ctx, vc, dc, uuid, placement)
	if err != nil {
		return VMotionCheckResult{}, err
	}
	checker := s.Client.ServiceContent.VmProvisioningChecker
	if checker == nil {
		return VMotionCheckResult{}, fmt.Errorf("checking relocation: native checker unavailable")
	}
	response, err := methods.CheckRelocate_Task(ctx, s.Client.Client, &types.CheckRelocate_Task{
		This: *checker, Vm: vm.Reference(), Spec: spec,
	})
	if err != nil || response == nil || response.Returnval.Type != "Task" || response.Returnval.Value == "" {
		return VMotionCheckResult{}, fmt.Errorf("checking relocation: native check submission failed")
	}
	info, err := object.NewTask(s.Client.Client, response.Returnval).WaitForResult(ctx)
	if err != nil || info == nil {
		return VMotionCheckResult{}, fmt.Errorf("checking relocation: native check task failed")
	}
	result, err := interpretVMotionCheck(info.Result, vm.Reference())
	if err != nil {
		return VMotionCheckResult{}, err
	}
	target, _, err := b.session(ctx, placement.VCenter, placement.Datacenter)
	if err != nil {
		return VMotionCheckResult{}, err
	}
	if err := checkVMotionHosts(ctx, target, *spec.Pool, info.Result.(types.ArrayOfCheckResult)); err != nil {
		return VMotionCheckResult{}, err
	}
	return result, nil
}

func checkVMotionHosts(ctx context.Context, target *Session, pool types.ManagedObjectReference, checks types.ArrayOfCheckResult) error {
	owner, err := object.NewResourcePool(target.Client.Client, pool).Owner(ctx)
	if err != nil {
		return fmt.Errorf("checking relocation hosts: destination pool owner unavailable")
	}
	for _, check := range checks.CheckResult {
		host := object.NewHostSystem(target.Client.Client, *check.Host)
		var properties mo.HostSystem
		if err := host.Properties(ctx, host.Reference(), []string{"parent"}, &properties); err != nil || properties.Parent == nil {
			return fmt.Errorf("checking relocation hosts: destination host ownership unavailable")
		}
		if *properties.Parent != owner.Reference() {
			return fmt.Errorf("checking relocation hosts: native result host is outside destination compute resource")
		}
	}
	return nil
}

func interpretVMotionCheck(result any, vm types.ManagedObjectReference) (VMotionCheckResult, error) {
	checks, ok := result.(types.ArrayOfCheckResult)
	if !ok || len(checks.CheckResult) == 0 || len(checks.CheckResult) > 256 {
		return VMotionCheckResult{}, fmt.Errorf("interpreting relocation check: native evidence missing or unknown")
	}
	var findings []VMotionFinding
	for _, check := range checks.CheckResult {
		if check.Vm == nil || *check.Vm != vm || check.Host == nil || check.Host.Type != "HostSystem" || check.Host.Value == "" {
			return VMotionCheckResult{}, fmt.Errorf("interpreting relocation check: VM or host identity unavailable or mismatched")
		}
		if len(check.Warning)+len(check.Error) > 64-len(findings) {
			return VMotionCheckResult{}, fmt.Errorf("interpreting relocation check: native finding limit exceeded")
		}
		for range check.Warning {
			findings = append(findings, VMotionFinding{Severity: "Warning", Message: "native relocation checker reported a nonfatal warning"})
		}
		for range check.Error {
			findings = append(findings, VMotionFinding{Severity: "Error", Message: "native relocation checker reported a fatal incompatibility"})
		}
	}
	return VMotionCheckResult{Findings: findings}, nil
}

func mutationResult(owner string, task *types.ManagedObjectReference, err error) (VMotionSubmission, error) {
	if err != nil {
		// Even a SOAP RuntimeFault can describe an ambiguous downstream failure.
		// Conservatively treat every post-dispatch error as non-replayable.
		return VMotionSubmission{State: VMotionSubmissionUnknown}, nil
	}
	result := VMotionSubmission{State: VMotionSubmissionAcknowledged}
	if task != nil {
		if task.Type != "Task" || task.Value == "" {
			return VMotionSubmission{State: VMotionSubmissionUnknown}, nil
		}
		result.TaskReference = &VMotionTaskReference{OwnerVCenter: owner, TaskID: task.Value}
	}
	return result, nil
}

func (b *vmotionBackend) Relocate(ctx context.Context, vc, dc, uuid string, placement VMotionPlacement) (VMotionSubmission, error) {
	s, vm, spec, err := b.relocation(ctx, vc, dc, uuid, placement)
	if err != nil {
		return VMotionSubmission{}, err
	}
	if err := ctx.Err(); err != nil {
		return VMotionSubmission{}, fmt.Errorf("submitting relocation: %w", err)
	}
	// Use the SOAP client directly, not a caller-installed retry wrapper.
	response, err := methods.RelocateVM_Task(ctx, mutationClient(s), &types.RelocateVM_Task{
		This: vm.Reference(), Spec: spec, Priority: types.VirtualMachineMovePriorityDefaultPriority,
	})
	if err != nil || response == nil {
		return VMotionSubmission{State: VMotionSubmissionUnknown}, nil
	}
	return mutationResult(vc, &response.Returnval, nil)
}

func (b *vmotionBackend) powerVM(ctx context.Context, vc, dc, uuid, privilege string) (*Session, *object.VirtualMachine, error) {
	s, _, err := b.session(ctx, vc, dc)
	if err != nil {
		return nil, nil, err
	}
	vm, identity, err := uniqueVM(ctx, s, vc, uuid)
	if err != nil {
		return nil, nil, err
	}
	want := string(types.VirtualMachinePowerStatePoweredOn)
	if privilege == "VirtualMachine.Interact.PowerOn" {
		want = string(types.VirtualMachinePowerStatePoweredOff)
	}
	if identity.PowerState != want {
		return nil, nil, fmt.Errorf("preparing VMotion power operation: unexpected power state")
	}
	if privilege == "VirtualMachine.Interact.PowerOff" && identity.GuestToolsRunningStatus != string(types.VirtualMachineToolsRunningStatusGuestToolsRunning) {
		return nil, nil, fmt.Errorf("preparing VMotion power operation: VMware Tools are not running for graceful shutdown")
	}
	if err := requireVMotionPrivileges(ctx, s, vm.Reference(), privilege); err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, fmt.Errorf("preparing VMotion power operation: %w", err)
	}
	return s, vm, nil
}

func (b *vmotionBackend) ShutdownGuest(ctx context.Context, vc, dc, uuid string) (VMotionSubmission, error) {
	s, vm, err := b.powerVM(ctx, vc, dc, uuid, "VirtualMachine.Interact.PowerOff")
	if err != nil {
		return VMotionSubmission{}, err
	}
	_, err = methods.ShutdownGuest(ctx, mutationClient(s), &types.ShutdownGuest{This: vm.Reference()})
	return mutationResult(vc, nil, err)
}

func (b *vmotionBackend) PowerOn(ctx context.Context, vc, dc, uuid string) (VMotionSubmission, error) {
	s, vm, err := b.powerVM(ctx, vc, dc, uuid, "VirtualMachine.Interact.PowerOn")
	if err != nil {
		return VMotionSubmission{}, err
	}
	response, err := methods.PowerOnVM_Task(ctx, mutationClient(s), &types.PowerOnVM_Task{This: vm.Reference()})
	if err != nil || response == nil {
		return VMotionSubmission{State: VMotionSubmissionUnknown}, nil
	}
	return mutationResult(vc, &response.Returnval, nil)
}

func (b *vmotionBackend) ObserveTask(ctx context.Context, vc, id string) (VMotionTaskObservation, error) {
	unknown := VMotionTaskObservation{State: VMotionTaskUnknown, Reason: "owning vCenter task evidence unavailable"}
	if id == "" {
		return unknown, fmt.Errorf("observing VMotion task: empty task ID")
	}
	s, _, err := b.session(ctx, vc, "")
	if err != nil {
		return unknown, err
	}
	task := object.NewTask(s.Client.Client, types.ManagedObjectReference{Type: "Task", Value: id})
	var observed mo.Task
	if err := task.Properties(ctx, task.Reference(), []string{"info.state"}, &observed); err != nil {
		return unknown, fmt.Errorf("observing VMotion task: owner-scoped lookup failed")
	}
	switch observed.Info.State {
	case types.TaskInfoStateQueued, types.TaskInfoStateRunning:
		return VMotionTaskObservation{State: VMotionTaskRunning}, nil
	case types.TaskInfoStateSuccess:
		return VMotionTaskObservation{State: VMotionTaskSucceeded}, nil
	case types.TaskInfoStateError:
		return VMotionTaskObservation{State: VMotionTaskFailed, Reason: "owning vCenter reported task failure"}, nil
	default:
		return unknown, nil
	}
}
