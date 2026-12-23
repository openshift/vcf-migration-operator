package vsphere

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"
)

// These tests are authored but deliberately not executed at the user's request.
func TestVMotionCheckEvidence(t *testing.T) {
	vm := types.ManagedObjectReference{Type: "VirtualMachine", Value: "vm-1"}
	host := types.ManagedObjectReference{Type: "HostSystem", Value: "host-1"}
	other := types.ManagedObjectReference{Type: "VirtualMachine", Value: "vm-2"}
	fault := types.LocalizedMethodFault{LocalizedMessage: "secret raw SDK output"}
	for _, tt := range []struct {
		name      string
		result    any
		wantError bool
		severity  string
	}{
		{name: "missing", wantError: true},
		{name: "unknown", result: "success", wantError: true},
		{name: "empty", result: types.ArrayOfCheckResult{}, wantError: true},
		{name: "missing VM", result: types.ArrayOfCheckResult{CheckResult: []types.CheckResult{{Host: &host}}}, wantError: true},
		{name: "wrong VM", result: types.ArrayOfCheckResult{CheckResult: []types.CheckResult{{Vm: &other, Host: &host}}}, wantError: true},
		{name: "missing host", result: types.ArrayOfCheckResult{CheckResult: []types.CheckResult{{Vm: &vm}}}, wantError: true},
		{name: "clean", result: types.ArrayOfCheckResult{CheckResult: []types.CheckResult{{Vm: &vm, Host: &host}}}},
		{name: "warning", result: types.ArrayOfCheckResult{CheckResult: []types.CheckResult{{Vm: &vm, Host: &host, Warning: []types.LocalizedMethodFault{fault}}}}, severity: "Warning"},
		{name: "fatal", result: types.ArrayOfCheckResult{CheckResult: []types.CheckResult{{Vm: &vm, Host: &host, Error: []types.LocalizedMethodFault{fault}}}}, severity: "Error"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := interpretVMotionCheck(tt.result, vm)
			if (err != nil) != tt.wantError {
				t.Fatalf("interpretVMotionCheck: error = %v, want error %t", err, tt.wantError)
			}
			if tt.severity != "" && (len(got.Findings) != 1 || got.Findings[0].Severity != tt.severity) {
				t.Fatalf("interpretVMotionCheck: findings = %+v", got.Findings)
			}
			if strings.Contains(fmt.Sprint(got), fault.LocalizedMessage) {
				t.Fatal("interpretVMotionCheck: leaked raw SDK output")
			}
		})
	}
}

func TestVMotionSubmissionUncertainty(t *testing.T) {
	for _, tt := range []struct {
		name  string
		task  *types.ManagedObjectReference
		err   error
		state VMotionSubmissionState
	}{
		{name: "shutdown accepted", state: VMotionSubmissionAcknowledged},
		{name: "task accepted", task: &types.ManagedObjectReference{Type: "Task", Value: "task-1"}, state: VMotionSubmissionAcknowledged},
		{name: "response loss", err: fmt.Errorf("connection reset"), state: VMotionSubmissionUnknown},
		{name: "missing task ID", task: &types.ManagedObjectReference{Type: "Task"}, state: VMotionSubmissionUnknown},
		{name: "wrong task type", task: &types.ManagedObjectReference{Type: "VirtualMachine", Value: "vm-1"}, state: VMotionSubmissionUnknown},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := mutationResult("owner.example.com", tt.task, tt.err)
			if err != nil || got.State != tt.state {
				t.Fatalf("mutationResult: got %+v, %v", got, err)
			}
			if got.TaskReference != nil && got.TaskReference.OwnerVCenter != "owner.example.com" {
				t.Fatalf("mutationResult: wrong owner %+v", got.TaskReference)
			}
		})
	}
}

func TestVMotionRejectsMismatchedResolver(t *testing.T) {
	for _, p := range []Params{
		{Server: "other.example.com", Datacenter: "dc"},
		{Server: "vc.example.com", Datacenter: "other"},
	} {
		backend := NewVMotionBackend(func(context.Context, string, string) (Params, error) { return p, nil })
		if _, err := backend.InspectVM(context.Background(), "vc.example.com", "dc", "uuid"); err == nil {
			t.Fatalf("InspectVM: accepted incompatible resolver %+v", p)
		}
	}
}

func TestVMotionThumbprintHonorsInsecurePolicy(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer server.Close()
	endpoint, err := url.Parse(server.URL + "/sdk")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	target := &Session{Client: &govmomi.Client{Client: &vim25.Client{Client: soap.NewClient(endpoint, true)}}}
	if _, err := verifiedVMotionThumbprint(context.Background(), target, false); err == nil {
		t.Fatal("verifiedVMotionThumbprint(insecure=false): accepted self-signed certificate")
	}
	thumbprint, err := verifiedVMotionThumbprint(context.Background(), target, true)
	if err != nil {
		t.Fatalf("verifiedVMotionThumbprint(insecure=true): %v", err)
	}
	want := soap.ThumbprintSHA256(server.Certificate())
	if thumbprint != want {
		t.Fatalf("verifiedVMotionThumbprint = %q, want %q", thumbprint, want)
	}
}

func TestVMotionCanceledBeforeResolver(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	backend := NewVMotionBackend(func(context.Context, string, string) (Params, error) {
		calls++
		return Params{}, fmt.Errorf("unexpected resolver call")
	})
	if _, err := backend.Relocate(ctx, "vc", "dc", "uuid", VMotionPlacement{}); err == nil || calls != 0 {
		t.Fatalf("Relocate: error %v, resolver calls %d", err, calls)
	}
}

func TestVMotionExactPlacementPath(t *testing.T) {
	for _, tt := range []struct {
		configured, resolved string
		want                 bool
	}{
		{"/DC/host/cluster/Resources", "/DC/host/cluster/Resources", true},
		{"/Other/host/cluster/Resources", "/Other/host/cluster/Resources", false},
		{"Resources", "/DC/host/cluster/Resources", false},
		{"/DC/host/*/Resources", "/DC/host/*/Resources", false},
	} {
		if got := exactPlacementPath(tt.configured, tt.resolved, "/DC/host/"); got != tt.want {
			t.Fatalf("exactPlacementPath(%q, %q): got %t", tt.configured, tt.resolved, got)
		}
	}
}

func TestRelocationPrivilegeForPowerState(t *testing.T) {
	for _, tt := range []struct {
		state types.VirtualMachinePowerState
		want  string
	}{
		{types.VirtualMachinePowerStatePoweredOn, "Resource.HotMigrate"},
		{types.VirtualMachinePowerStatePoweredOff, "Resource.ColdMigrate"},
	} {
		t.Run(string(tt.state), func(t *testing.T) {
			got, err := relocationPrivilegeForPowerState(string(tt.state))
			if err != nil || got != tt.want {
				t.Fatalf("relocationPrivilegeForPowerState(%q) = %q, %v; want %q", tt.state, got, err, tt.want)
			}
		})
	}
	if _, err := relocationPrivilegeForPowerState(string(types.VirtualMachinePowerStateSuspended)); err == nil {
		t.Fatal("relocationPrivilegeForPowerState accepted suspended VM")
	}
}

func TestVMotionUniqueVMInspection(t *testing.T) {
	simulator.Test(func(ctx context.Context, client *vim25.Client) {
		s := newTestSession(ctx, t, client)
		vms, err := s.Finder.VirtualMachineList(ctx, "*")
		if err != nil || len(vms) == 0 {
			t.Fatalf("VirtualMachineList: %v", err)
		}
		var properties mo.VirtualMachine
		if err := vms[0].Properties(ctx, vms[0].Reference(), []string{"config.uuid", "resourcePool", "runtime.host"}, &properties); err != nil {
			t.Fatalf("Properties: %v", err)
		}
		vm, identity, err := uniqueVM(ctx, s, "vc", properties.Config.Uuid)
		if err != nil || vm.Reference() != vms[0].Reference() || identity.PowerState == "" || identity.Host == "" {
			t.Fatalf("uniqueVM: identity %+v, error %v", identity, err)
		}
		placement, err := observeVMotionPlacement(ctx, s, "vc", vm, identity)
		if err != nil || placement.ResourcePoolPath == "" || len(placement.DatastorePaths) == 0 || len(placement.NetworkPaths) == 0 ||
			placement.HostComputeResourceRef != placement.ResourcePoolOwner {
			t.Fatalf("observeVMotionPlacement: %+v, %v", placement, err)
		}
		checks := types.ArrayOfCheckResult{CheckResult: []types.CheckResult{{Host: properties.Runtime.Host}}}
		if err := checkVMotionHosts(ctx, s, *properties.ResourcePool, checks); err != nil {
			t.Fatalf("checkVMotionHosts: %v", err)
		}
		checks.CheckResult[0].Host = &types.ManagedObjectReference{Type: "HostSystem", Value: "missing-host"}
		if err := checkVMotionHosts(ctx, s, *properties.ResourcePool, checks); err == nil {
			t.Fatal("checkVMotionHosts: accepted missing destination host")
		}
		if _, _, err := uniqueVM(ctx, s, "vc", "absent"); err == nil {
			t.Fatal("uniqueVM: accepted absent UUID")
		}
		if len(vms) < 2 {
			t.Fatal("uniqueVM: simulator needs two VMs for duplicate coverage")
		}
		duplicate := simulator.Map(ctx).Get(vms[1].Reference()).(*simulator.VirtualMachine)
		previous := duplicate.Config.Uuid
		duplicate.Config.Uuid = properties.Config.Uuid
		defer func() { duplicate.Config.Uuid = previous }()
		if _, _, err := uniqueVM(ctx, s, "vc", properties.Config.Uuid); err == nil {
			t.Fatal("uniqueVM: accepted duplicate BIOS UUID")
		}
	})
}

func TestVMotionOwnerScopedTaskObservation(t *testing.T) {
	simulator.Test(func(ctx context.Context, client *vim25.Client) {
		s := newTestSession(ctx, t, client)
		p := Params{Server: client.URL().Host, Datacenter: s.Datacenter, Username: t.Name()}
		key := cacheKey(p)
		if err := lockSessionCache(ctx); err != nil {
			t.Fatal(err)
		}
		sessionCache[key] = s
		<-sessionGate
		defer func() {
			if err := lockSessionCache(context.Background()); err != nil {
				t.Fatal(err)
			}
			delete(sessionCache, key)
			<-sessionGate
		}()
		var requestedOwner, requestedDC string
		backend := NewVMotionBackend(func(_ context.Context, vc, dc string) (Params, error) {
			requestedOwner, requestedDC = vc, dc
			return p, nil
		})
		vms, err := s.Finder.VirtualMachineList(ctx, "*")
		if err != nil || len(vms) == 0 {
			t.Fatalf("VirtualMachineList: %v", err)
		}
		task, err := vms[0].PowerOff(ctx)
		if err != nil {
			t.Fatalf("PowerOff: %v", err)
		}
		if err := task.Wait(ctx); err != nil {
			t.Fatalf("Wait: %v", err)
		}
		got, err := backend.ObserveTask(ctx, p.Server, task.Reference().Value)
		if err != nil || got.State != VMotionTaskSucceeded || requestedOwner != p.Server || requestedDC != "" {
			t.Fatalf("ObserveTask: %+v, error %v, owner %q, dc %q", got, err, requestedOwner, requestedDC)
		}
		got, err = backend.ObserveTask(ctx, p.Server, "missing-task")
		if err == nil || got.State != VMotionTaskUnknown {
			t.Fatalf("ObserveTask: missing task gave %+v, %v", got, err)
		}
		got, err = backend.ObserveTask(ctx, "wrong-owner", task.Reference().Value)
		if err == nil || got.State != VMotionTaskUnknown {
			t.Fatalf("ObserveTask: mismatched owner gave %+v, %v", got, err)
		}
	})
}

func TestVMotionFrozenRelocationSpecification(t *testing.T) {
	simulator.Test(func(ctx context.Context, client *vim25.Client) {
		s := newTestSession(ctx, t, client)
		s.Client.SessionManager = session.NewManager(client)
		vms, err := s.Finder.VirtualMachineList(ctx, "*")
		if err != nil || len(vms) == 0 {
			t.Fatalf("VirtualMachineList: %v", err)
		}
		pools, err := s.Finder.ResourcePoolList(ctx, "*")
		if err != nil || len(pools) == 0 {
			t.Fatalf("ResourcePoolList: %v", err)
		}
		datastores, err := s.Finder.DatastoreList(ctx, "*")
		if err != nil || len(datastores) == 0 {
			t.Fatalf("DatastoreList: %v", err)
		}
		networks, err := s.Finder.NetworkList(ctx, "*")
		if err != nil || len(networks) == 0 {
			t.Fatalf("NetworkList: %v", err)
		}
		networkPath, err := find.InventoryPath(ctx, client, networks[0].Reference())
		if err != nil {
			t.Fatalf("InventoryPath: %v", err)
		}
		placement := VMotionPlacement{VCenter: "vc", Datacenter: s.Datacenter,
			ResourcePool: pools[0].InventoryPath, Datastore: datastores[0].InventoryPath, Network: networkPath}
		biosUUID := vms[0].UUID(ctx)
		if biosUUID == "" {
			t.Fatal("UUID: missing identity")
		}
		if _, err := relocationSpec(ctx, s, s, Params{}, vms[0], "changed-bios-uuid", placement); err == nil {
			t.Fatal("relocationSpec: accepted changed UUID")
		}
		spec, err := relocationSpec(ctx, s, s, Params{}, vms[0], biosUUID, placement)
		if err != nil {
			t.Fatalf("relocationSpec: %v", err)
		}
		if spec.Host != nil || spec.Pool == nil || *spec.Pool != pools[0].Reference() ||
			spec.Datastore == nil || *spec.Datastore != datastores[0].Reference() || len(spec.DeviceChange) != 1 {
			t.Fatalf("relocationSpec: unexpected frozen specification %+v", spec)
		}
		for _, path := range []string{"/OtherDC/host/Resources", datastores[0].InventoryPath, "*"} {
			invalid := placement
			invalid.ResourcePool = path
			if _, err := relocationSpec(ctx, s, s, Params{}, vms[0], biosUUID, invalid); err == nil {
				t.Fatalf("relocationSpec: accepted invalid pool %q", path)
			}
		}
	})
}

type vmotionHTTPRecorder struct{ requests int }

func (r *vmotionHTTPRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	r.requests++
	if req.GetBody != nil {
		return nil, fmt.Errorf("replayable mutation body")
	}
	return nil, fmt.Errorf("lost response after dispatch")
}

func TestVMotionMutationRedirectIsNotFollowed(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Redirect(w, r, "/replayed", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	endpoint, err := url.Parse(server.URL + "/sdk")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	s := &Session{Client: &govmomi.Client{Client: &vim25.Client{Client: soap.NewClient(endpoint, true)}}}
	_, err = methods.ShutdownGuest(context.Background(), mutationClient(s), &types.ShutdownGuest{
		This: types.ManagedObjectReference{Type: "VirtualMachine", Value: "vm-1"},
	})
	if err == nil || requests.Load() != 1 {
		t.Fatalf("ShutdownGuest: requests %d, error %v; want one rejected redirect", requests.Load(), err)
	}
}

func TestVMotionSessionAcceptsCaseInsensitiveServerMatch(t *testing.T) {
	b := &vmotionBackend{
		resolve: func(context.Context, string, string) (Params, error) {
			return Params{Server: "Source.Example.Com:1", Datacenter: "SourceDC"}, nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, _, err := b.session(ctx, "source.example.com:1", "SourceDC")
	if err == nil || strings.Contains(err.Error(), "scope mismatch") {
		t.Fatalf("session with different hostname casing returned %v, want connection error instead of scope mismatch", err)
	}
}

func TestVMotionMutationResponseLossIsNotReplayed(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Error("response writer cannot hijack connection")
			return
		}
		conn, _, err := hijacker.Hijack()
		if err != nil {
			t.Errorf("Hijack: %v", err)
			return
		}
		_ = conn.Close()
	}))
	defer server.Close()
	endpoint, err := url.Parse(server.URL + "/sdk")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	s := &Session{Client: &govmomi.Client{Client: &vim25.Client{Client: soap.NewClient(endpoint, true)}}}
	_, callErr := methods.ShutdownGuest(context.Background(), mutationClient(s), &types.ShutdownGuest{
		This: types.ManagedObjectReference{Type: "VirtualMachine", Value: "vm-1"},
	})
	got, err := mutationResult("vc", nil, callErr)
	if err != nil || callErr == nil || requests.Load() != 1 || got.State != VMotionSubmissionUnknown {
		t.Fatalf("ShutdownGuest: requests %d, submission %+v, call error %v, result error %v", requests.Load(), got, callErr, err)
	}
}

func TestVMotionColdReadinessAndGuestToolsCheck(t *testing.T) {
	simulator.Test(func(ctx context.Context, client *vim25.Client) {
		s := newTestSession(ctx, t, client)
		s.Client.SessionManager = session.NewManager(client)
		p := Params{Server: client.URL().Host, Datacenter: s.Datacenter, Username: t.Name(), Insecure: true}
		key := cacheKey(p)
		if err := lockSessionCache(ctx); err != nil {
			t.Fatal(err)
		}
		sessionCache[key] = s
		<-sessionGate
		defer func() {
			if err := lockSessionCache(context.Background()); err != nil {
				t.Fatal(err)
			}
			delete(sessionCache, key)
			<-sessionGate
		}()

		vms, err := s.Finder.VirtualMachineList(ctx, "*")
		if err != nil || len(vms) == 0 {
			t.Fatalf("VirtualMachineList: %v", err)
		}
		pools, err := s.Finder.ResourcePoolList(ctx, "*")
		if err != nil || len(pools) == 0 {
			t.Fatalf("ResourcePoolList: %v", err)
		}
		datastores, err := s.Finder.DatastoreList(ctx, "*")
		if err != nil || len(datastores) == 0 {
			t.Fatalf("DatastoreList: %v", err)
		}
		networks, err := s.Finder.NetworkList(ctx, "*")
		if err != nil || len(networks) == 0 {
			t.Fatalf("NetworkList: %v", err)
		}
		networkPath, err := find.InventoryPath(ctx, client, networks[0].Reference())
		if err != nil {
			t.Fatalf("InventoryPath: %v", err)
		}
		var properties mo.VirtualMachine
		if err := vms[0].Properties(ctx, vms[0].Reference(), []string{"config.uuid"}, &properties); err != nil {
			t.Fatalf("Properties: %v", err)
		}
		biosUUID := properties.Config.Uuid
		placement := VMotionPlacement{
			VCenter: p.Server, Datacenter: s.Datacenter,
			ResourcePool: pools[0].InventoryPath, Datastore: datastores[0].InventoryPath, Network: networkPath,
		}
		backend := NewVMotionBackend(func(context.Context, string, string) (Params, error) { return p, nil })

		simVM := simulator.Map(ctx).Get(vms[0].Reference()).(*simulator.VirtualMachine)
		prevTools := simVM.Guest.ToolsRunningStatus
		defer func() { simVM.Guest.ToolsRunningStatus = prevTools }()

		simVM.Guest.ToolsRunningStatus = string(types.VirtualMachineToolsRunningStatusGuestToolsNotRunning)
		inspected, err := backend.InspectVM(ctx, p.Server, s.Datacenter, biosUUID)
		if err != nil {
			t.Fatalf("InspectVM: %v", err)
		}
		if inspected.GuestToolsRunningStatus != string(types.VirtualMachineToolsRunningStatusGuestToolsNotRunning) {
			t.Fatalf("GuestToolsRunningStatus = %q, want guestToolsNotRunning", inspected.GuestToolsRunningStatus)
		}
		if err := backend.CheckColdReadiness(ctx, p.Server, s.Datacenter, biosUUID, placement); err == nil {
			t.Fatal("CheckColdReadiness: accepted VM with guestToolsNotRunning")
		}
		if _, err := backend.ShutdownGuest(ctx, p.Server, s.Datacenter, biosUUID); err == nil {
			t.Fatal("ShutdownGuest: accepted VM with guestToolsNotRunning")
		}

		simVM.Guest.ToolsRunningStatus = string(types.VirtualMachineToolsRunningStatusGuestToolsRunning)
		inspected, err = backend.InspectVM(ctx, p.Server, s.Datacenter, biosUUID)
		if err != nil {
			t.Fatalf("InspectVM: %v", err)
		}
		if inspected.GuestToolsRunningStatus != string(types.VirtualMachineToolsRunningStatusGuestToolsRunning) {
			t.Fatalf("GuestToolsRunningStatus = %q, want guestToolsRunning", inspected.GuestToolsRunningStatus)
		}
		if err := backend.CheckColdReadiness(ctx, p.Server, s.Datacenter, biosUUID, placement); err != nil {
			t.Fatalf("CheckColdReadiness: %v", err)
		}

		// Invalid target placement must be rejected before shutdown.
		badPlacement := placement
		badPlacement.ResourcePool = "/OtherDC/host/Resources"
		if err := backend.CheckColdReadiness(ctx, p.Server, s.Datacenter, biosUUID, badPlacement); err == nil {
			t.Fatal("CheckColdReadiness: accepted invalid target placement")
		}

		// Powered-off VM is rejected by CheckColdReadiness (pre-shutdown requires poweredOn).
		task, err := vms[0].PowerOff(ctx)
		if err != nil {
			t.Fatalf("PowerOff: %v", err)
		}
		if err := task.Wait(ctx); err != nil {
			t.Fatalf("PowerOff Wait: %v", err)
		}
		if err := backend.CheckColdReadiness(ctx, p.Server, s.Datacenter, biosUUID, placement); err == nil {
			t.Fatal("CheckColdReadiness: accepted poweredOff VM")
		}
	})
}

func TestVMotionMutationTransportDoesNotReplay(t *testing.T) {
	recorder := &vmotionHTTPRecorder{}
	transport := vmotionMutationTransport{base: recorder}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://vc/sdk", strings.NewReader("request"))
	if err != nil {
		t.Fatalf("NewRequestWithContext: %v", err)
	}
	_, err = transport.RoundTrip(req)
	if err == nil || recorder.requests != 1 {
		t.Fatalf("RoundTrip: calls %d, error %v", recorder.requests, err)
	}
}
