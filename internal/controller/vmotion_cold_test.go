package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/vsphere"
)

const (
	coldTestLocSource   = "source"
	coldTestLocDest     = "dest"
	coldTestPowerOn     = "poweredOn"
	coldTestPowerOff    = "poweredOff"
	coldTestCPNode0Name = "cp-0"
)

func assertColdOutcomesSucceeded(t *testing.T, n migrationv1alpha1.NodeMigrationProgress) {
	t.Helper()
	if n.ShutdownOutcome == nil || n.ShutdownOutcome.State != migrationv1alpha1.NodeMigrationOutcomeSucceeded ||
		n.RelocationOutcome == nil || n.RelocationOutcome.State != migrationv1alpha1.NodeMigrationOutcomeSucceeded ||
		n.PowerOnOutcome == nil || n.PowerOnOutcome.State != migrationv1alpha1.NodeMigrationOutcomeSucceeded {
		t.Fatalf("did not retain all three separate outcomes: shutdown=%+v relocate=%+v powerOn=%+v", n.ShutdownOutcome, n.RelocationOutcome, n.PowerOnOutcome)
	}
}

func assertColdSequence(t *testing.T, sequence []string) {
	t.Helper()
	joined := strings.Join(sequence, " -> ")
	for _, want := range []string{"CheckColdReadiness", "ShutdownGuest", "CheckRelocate:poweredOff", "Relocate", "ObserveTask:task-1", "PowerOn", "ObserveTask:poweron-task-1"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("sequence %q missing %q", joined, want)
		}
	}
	if strings.Contains(joined, "CheckRelocate:poweredOn") {
		t.Fatalf("powered-on CheckRelocate ran in Cold mode: %q", joined)
	}
}

func newColdVMotionFixture(t *testing.T, workersDone bool) (*VmwareCloudFoundationMigrationReconciler, *migrationv1alpha1.VmwareCloudFoundationMigration, *hotControlPlaneTestBackend, map[string]string, map[string]string) {
	t.Helper()
	r, m, backend := newHotControlPlaneFixture(t)
	m.Spec.NodeMigration.Workers.VMotion.Mode = migrationv1alpha1.VMotionModeCold
	m.Spec.NodeMigration.ControlPlane.VMotion.Mode = migrationv1alpha1.VMotionModeCold
	saved := m.Status.DeepCopy()
	if err := r.Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	saved.NodeMigration.FrozenPlan.Mode = migrationv1alpha1.VMotionModeCold
	saved.NodeMigration.Workers.RequestedMode = migrationv1alpha1.VMotionModeCold
	saved.NodeMigration.ControlPlane.RequestedMode = migrationv1alpha1.VMotionModeCold
	for i := range saved.NodeMigration.Workers.Nodes {
		saved.NodeMigration.Workers.Nodes[i].RequestedMode = migrationv1alpha1.VMotionModeCold
		if workersDone {
			saved.NodeMigration.Workers.Nodes[i].State = migrationv1alpha1.NodeMigrationStateSucceeded
			saved.NodeMigration.Workers.Nodes[i].ObservedMode = migrationv1alpha1.VMotionModeCold
		} else {
			saved.NodeMigration.Workers.Nodes[i].State = migrationv1alpha1.NodeMigrationStatePending
			saved.NodeMigration.Workers.Nodes[i].ObservedMode = ""
		}
	}
	if workersDone {
		saved.NodeMigration.Workers.ObservedMode = migrationv1alpha1.VMotionModeCold
		saved.NodeMigration.Workers.Succeeded = int32(len(saved.NodeMigration.Workers.Nodes))
		saved.NodeMigration.Workers.Pending = 0
	} else {
		saved.NodeMigration.Workers.ObservedMode = ""
		saved.NodeMigration.Workers.Succeeded = 0
		saved.NodeMigration.Workers.Pending = int32(len(saved.NodeMigration.Workers.Nodes))
	}
	for i := range saved.NodeMigration.ControlPlane.Nodes {
		saved.NodeMigration.ControlPlane.Nodes[i].RequestedMode = migrationv1alpha1.VMotionModeCold
	}
	m.Status = *saved
	if err := r.Status().Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	m = readExecution(t, r, m)

	// Add a Lease for the worker node so worker recovery can verify renewal.
	workerName := m.Status.NodeMigration.Workers.Nodes[0].Name
	workerUID := m.Status.NodeMigration.Workers.Nodes[0].NodeUID
	holder := workerName
	baseline := metav1.NewMicroTime(time.Now().Add(-time.Minute))
	if _, err := r.KubeClient.CoordinationV1().Leases("kube-node-lease").Create(context.Background(), &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "kube-node-lease", Name: workerName, UID: types.UID("lease-" + workerName),
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Node", Name: workerName, UID: workerUID}},
		},
		Spec: coordinationv1.LeaseSpec{HolderIdentity: &holder, RenewTime: &baseline},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	// Track per-UUID simulated VM location ("source"/"dest") and power state ("poweredOn"/"poweredOff").
	location := map[string]string{}
	power := map[string]string{}
	vmNameByUUID := map[string]string{}
	for _, n := range m.Status.NodeMigration.Workers.Nodes {
		id := strings.ToLower(n.VMBIOSUUID)
		vmNameByUUID[id] = n.Name
		if workersDone {
			location[id] = coldTestLocDest
		} else {
			location[id] = coldTestLocSource
		}
		power[id] = coldTestPowerOn
	}
	for _, n := range m.Status.NodeMigration.ControlPlane.Nodes {
		id := strings.ToLower(n.VMBIOSUUID)
		vmNameByUUID[id] = n.Name
		location[id] = coldTestLocSource
		power[id] = coldTestPowerOn
	}

	sourceOwner := vsphere.VMotionManagedObjectReference{VCenter: cleanupTestSource, Datacenter: vmotionPlanTestSourceDatacenter, Type: "ClusterComputeResource", Value: "src-cluster"}
	targetOwner := vsphere.VMotionManagedObjectReference{VCenter: executionTestTargetVC, Datacenter: executionTestTargetDC, Type: "ClusterComputeResource", Value: "dst-cluster"}

	backend.inspect = func(_ context.Context, server, dc, uuid string) (vsphere.VMotionVM, error) {
		id := strings.ToLower(uuid)
		name := vmNameByUUID[id]
		if sameVMotionVCenter(server, executionTestTargetVC) {
			if location[id] != coldTestLocDest {
				return vsphere.VMotionVM{}, fmt.Errorf("vm %s not yet on destination", uuid)
			}
			return vsphere.VMotionVM{
				BIOSUUID: uuid, InventoryPath: "/TargetDC/vm/" + name, PowerState: power[id],
				GuestToolsRunningStatus: "guestToolsRunning",
				Host:                    "/TargetDC/host/TargetCluster/host",
				ResourcePoolPath:        hotCPTestTargetResourcePool,
				ResourcePoolRef:         vsphere.VMotionManagedObjectReference{VCenter: executionTestTargetVC, Datacenter: executionTestTargetDC, Type: "ResourcePool", Value: "dst-pool"},
				ResourcePoolOwner:       targetOwner,
				HostComputeResourceRef:  targetOwner,
				DatastorePaths:          []string{"/TargetDC/datastore/ds"},
				NetworkPaths:            []string{"/TargetDC/network/net"},
			}, nil
		}
		if location[id] != coldTestLocSource {
			return vsphere.VMotionVM{}, fmt.Errorf("vm %s no longer on source", uuid)
		}
		return vsphere.VMotionVM{
			BIOSUUID: uuid, InventoryPath: "/SourceDC/vm/" + name, PowerState: power[id],
			GuestToolsRunningStatus: "guestToolsRunning",
			Host:                    "/SourceDC/host/SourceCluster/host",
			ResourcePoolPath:        "/SourceDC/host/SourceCluster/Resources",
			ResourcePoolRef:         vsphere.VMotionManagedObjectReference{VCenter: cleanupTestSource, Datacenter: vmotionPlanTestSourceDatacenter, Type: "ResourcePool", Value: "src-pool"},
			ResourcePoolOwner:       sourceOwner,
			HostComputeResourceRef:  sourceOwner,
			DatastorePaths:          []string{"/SourceDC/datastore/ds"},
			NetworkPaths:            []string{"/SourceDC/network/net"},
		}, nil
	}
	return r, m, backend, location, power
}

func TestColdWorkerFullLifecycle(t *testing.T) {
	r, m, backend, location, power := newColdVMotionFixture(t, false)
	worker := m.Status.NodeMigration.Workers.Nodes[0]
	uuid := strings.ToLower(worker.VMBIOSUUID)

	// Move pods off worker so drain succeeds immediately.
	moveExecutionTestPodsOffWorker(t, r)

	var sequence []string
	backend.checkColdReadiness = func(_ context.Context, vc, dc, id string, _ vsphere.VMotionPlacement) error {
		sequence = append(sequence, "CheckColdReadiness")
		if power[strings.ToLower(id)] != coldTestPowerOn {
			return fmt.Errorf("expected poweredOn during CheckColdReadiness")
		}
		return nil
	}
	backend.checkRelocate = func(_ context.Context, vc, dc, id string, _ vsphere.VMotionPlacement) (vsphere.VMotionCheckResult, error) {
		sequence = append(sequence, "CheckRelocate:"+power[strings.ToLower(id)])
		if power[strings.ToLower(id)] != coldTestPowerOff {
			return vsphere.VMotionCheckResult{}, fmt.Errorf("Cold CheckRelocate must only run when poweredOff, got %q", power[strings.ToLower(id)])
		}
		return vsphere.VMotionCheckResult{}, nil
	}
	backend.shutdownGuest = func(_ context.Context, vc, dc, id string) (vsphere.VMotionSubmission, error) {
		sequence = append(sequence, "ShutdownGuest")
		power[strings.ToLower(id)] = coldTestPowerOff
		return vsphere.VMotionSubmission{State: vsphere.VMotionSubmissionAcknowledged}, nil
	}
	backend.submit = func(_ context.Context, vc, dc, id string, _ vsphere.VMotionPlacement) (vsphere.VMotionSubmission, error) {
		sequence = append(sequence, "Relocate")
		location[strings.ToLower(id)] = coldTestLocDest
		return acknowledgedRelocation()
	}
	backend.powerOn = func(_ context.Context, vc, dc, id string) (vsphere.VMotionSubmission, error) {
		sequence = append(sequence, "PowerOn")
		power[strings.ToLower(id)] = coldTestPowerOn
		return vsphere.VMotionSubmission{
			State:         vsphere.VMotionSubmissionAcknowledged,
			TaskReference: &vsphere.VMotionTaskReference{OwnerVCenter: executionTestTargetVC, TaskID: "poweron-task-1"},
		}, nil
	}
	backend.observe = func(_ context.Context, vc, taskID string) (vsphere.VMotionTaskObservation, error) {
		sequence = append(sequence, "ObserveTask:"+taskID)
		return vsphere.VMotionTaskObservation{State: vsphere.VMotionTaskSucceeded}, nil
	}
	r.VMotionBackend = backend

	step := func() {
		t.Helper()
		m = readExecution(t, r, m)
		if stop, _, err := r.reconcileVMotionAction(context.Background(), m); err != nil {
			t.Fatalf("reconcileVMotionAction: %v", err)
		} else if stop {
			return
		}
		m = readExecution(t, r, m)
		if _, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment"); err != nil {
			t.Fatalf("reconcileHotWorkers: %v", err)
		}
	}

	// 1. Pending -> Preparing
	step()
	m = readExecution(t, r, m)
	if m.Status.NodeMigration.Workers.Nodes[0].State != migrationv1alpha1.NodeMigrationStatePreparing {
		t.Fatalf("step 1 state = %q, want Preparing", m.Status.NodeMigration.Workers.Nodes[0].State)
	}

	// 2. Preparing -> Cordon, Drain, CheckColdReadiness, Submit ShutdownGuest (Migrating)
	step()
	m = readExecution(t, r, m)
	if m.Status.NodeMigration.Workers.Nodes[0].State != migrationv1alpha1.NodeMigrationStateMigrating {
		t.Fatalf("step 2 state = %q, want Migrating", m.Status.NodeMigration.Workers.Nodes[0].State)
	}
	if a := m.Status.NodeMigration.ActiveAction; a == nil || a.Kind != migrationv1alpha1.NodeMigrationActionShutdownGuest {
		t.Fatalf("step 2 active action = %+v, want ShutdownGuest", a)
	}

	// 3. Observe ShutdownGuest -> poweredOff (ShutdownOutcome Succeeded), then hands off to post-shutdown CheckRelocate + Submit RelocateVM
	step()
	m = readExecution(t, r, m)
	if m.Status.NodeMigration.Workers.Nodes[0].ShutdownOutcome == nil || m.Status.NodeMigration.Workers.Nodes[0].ShutdownOutcome.State != migrationv1alpha1.NodeMigrationOutcomeSucceeded {
		t.Fatalf("step 3 ShutdownOutcome = %+v, want Succeeded", m.Status.NodeMigration.Workers.Nodes[0].ShutdownOutcome)
	}
	if a := m.Status.NodeMigration.ActiveAction; a == nil || a.Kind != migrationv1alpha1.NodeMigrationActionRelocateVM {
		t.Fatalf("step 3 active action = %+v, want RelocateVM", a)
	}

	// 4. Observe RelocateVM -> Succeeded (RelocationOutcome Succeeded), then hands off to destination inspect + Submit PowerOnVM
	step()
	m = readExecution(t, r, m)
	if m.Status.NodeMigration.Workers.Nodes[0].RelocationOutcome == nil || m.Status.NodeMigration.Workers.Nodes[0].RelocationOutcome.State != migrationv1alpha1.NodeMigrationOutcomeSucceeded {
		t.Fatalf("step 4 RelocationOutcome = %+v, want Succeeded", m.Status.NodeMigration.Workers.Nodes[0].RelocationOutcome)
	}
	if a := m.Status.NodeMigration.ActiveAction; a == nil || a.Kind != migrationv1alpha1.NodeMigrationActionPowerOnVM || a.OwnerVCenter != executionTestTargetVC {
		t.Fatalf("step 4 active action = %+v, want PowerOnVM on destination", a)
	}

	// 5. Observe PowerOnVM -> Succeeded (PowerOnOutcome Succeeded), then hands off to recovery (WaitingForNode)
	step()
	m = readExecution(t, r, m)
	n := m.Status.NodeMigration.Workers.Nodes[0]
	assertColdOutcomesSucceeded(t, n)
	if n.State != migrationv1alpha1.NodeMigrationStateWaitingForNode {
		t.Fatalf("step 5 state = %q, want WaitingForNode", n.State)
	}

	// 6. Record lease baseline
	step()
	// Renew lease strictly after recovery started
	lease, err := r.KubeClient.CoordinationV1().Leases("kube-node-lease").Get(context.Background(), worker.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	renewed := metav1.NewMicroTime(time.Now().Add(time.Second))
	lease.Spec.RenewTime = &renewed
	if _, err := r.KubeClient.CoordinationV1().Leases("kube-node-lease").Update(context.Background(), lease, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	// 7. Complete recovery -> Succeeded, ObservedMode = Cold, uncordon restored
	step()
	m = readExecution(t, r, m)
	n = m.Status.NodeMigration.Workers.Nodes[0]
	if n.State != migrationv1alpha1.NodeMigrationStateSucceeded || n.ObservedMode != migrationv1alpha1.VMotionModeCold || m.Status.NodeMigration.Workers.ObservedMode != migrationv1alpha1.VMotionModeCold {
		t.Fatalf("step 7 worker = %+v, role observedMode = %q", n, m.Status.NodeMigration.Workers.ObservedMode)
	}
	node, err := r.KubeClient.CoreV1().Nodes().Get(context.Background(), worker.Name, metav1.GetOptions{})
	if err != nil || node.Spec.Unschedulable {
		t.Fatalf("worker remained unschedulable: %v", err)
	}

	// Confirm powered-on CheckRelocate was NEVER called and exact Cold sequence ran.
	_ = uuid
	assertColdSequence(t, sequence)
}

func TestColdControlPlaneFullLifecycleAndPipelineGating(t *testing.T) {
	r, m, backend, location, power := newColdVMotionFixture(t, true)
	if !r.canRunVMotionExecutionStages(m, migrationv1alpha1.MigrationStateRunning) {
		t.Fatal("canRunVMotionExecutionStages returned false for Cold mode")
	}

	// Move pods off cp-0 so drain succeeds.
	pods, err := r.KubeClient.CoreV1().Pods("").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.Spec.NodeName == coldTestCPNode0Name && p.Annotations[corev1.MirrorPodAnnotationKey] == "" {
			p.Spec.NodeName = "cp-2"
			if _, err := r.KubeClient.CoreV1().Pods(p.Namespace).Update(context.Background(), p, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
	}

	backend.shutdownGuest = func(_ context.Context, _, _, id string) (vsphere.VMotionSubmission, error) {
		power[strings.ToLower(id)] = coldTestPowerOff
		return vsphere.VMotionSubmission{State: vsphere.VMotionSubmissionAcknowledged}, nil
	}
	backend.submit = func(_ context.Context, _, _, id string, _ vsphere.VMotionPlacement) (vsphere.VMotionSubmission, error) {
		location[strings.ToLower(id)] = coldTestLocDest
		return acknowledgedRelocation()
	}
	backend.powerOn = func(_ context.Context, _, _, id string) (vsphere.VMotionSubmission, error) {
		power[strings.ToLower(id)] = coldTestPowerOn
		return vsphere.VMotionSubmission{
			State:         vsphere.VMotionSubmissionAcknowledged,
			TaskReference: &vsphere.VMotionTaskReference{OwnerVCenter: executionTestTargetVC, TaskID: "cp-poweron-1"},
		}, nil
	}
	backend.observe = func(_ context.Context, _, _ string) (vsphere.VMotionTaskObservation, error) {
		return vsphere.VMotionTaskObservation{State: vsphere.VMotionTaskSucceeded}, nil
	}
	r.VMotionBackend = backend

	step := func() {
		t.Helper()
		m = readExecution(t, r, m)
		if stop, _, err := r.reconcileVMotionAction(context.Background(), m); err != nil {
			t.Fatalf("reconcileVMotionAction: %v", err)
		} else if stop {
			return
		}
		m = readExecution(t, r, m)
		if _, err := r.reconcileHotControlPlane(context.Background(), m, backend, "operator-ns", "operator-deployment"); err != nil {
			t.Fatalf("reconcileHotControlPlane: %v", err)
		}
	}

	// Pending -> Preparing -> ShutdownGuest -> RelocateVM -> PowerOnVM -> WaitingForNode -> Lease baseline
	for i := 0; i < 6; i++ {
		step()
	}
	lease, err := r.KubeClient.CoordinationV1().Leases("kube-node-lease").Get(context.Background(), coldTestCPNode0Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	renewed := metav1.NewMicroTime(time.Now().Add(time.Second))
	lease.Spec.RenewTime = &renewed
	if _, err := r.KubeClient.CoordinationV1().Leases("kube-node-lease").Update(context.Background(), lease, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	step()
	m = readExecution(t, r, m)
	cp0 := m.Status.NodeMigration.ControlPlane.Nodes[0]
	if cp0.State != migrationv1alpha1.NodeMigrationStateSucceeded || cp0.ObservedMode != migrationv1alpha1.VMotionModeCold {
		t.Fatalf("cp-0 = %+v, want Succeeded Cold", cp0)
	}
}

func TestColdPostShutdownCheckRelocateFailureSetsInterventionWithoutAbortOrPowerOn(t *testing.T) {
	r, m, backend, _, power := newColdVMotionFixture(t, false)
	moveExecutionTestPodsOffWorker(t, r)
	powerOnCalled := false
	backend.shutdownGuest = func(_ context.Context, _, _, id string) (vsphere.VMotionSubmission, error) {
		power[strings.ToLower(id)] = coldTestPowerOff
		return vsphere.VMotionSubmission{State: vsphere.VMotionSubmissionAcknowledged}, nil
	}
	backend.checkRelocate = func(_ context.Context, _, _, _ string, _ vsphere.VMotionPlacement) (vsphere.VMotionCheckResult, error) {
		return vsphere.VMotionCheckResult{
			Findings: []vsphere.VMotionFinding{{Severity: "Error", Message: "datastore inaccessible"}},
		}, nil
	}
	backend.powerOn = func(_ context.Context, _, _, _ string) (vsphere.VMotionSubmission, error) {
		powerOnCalled = true
		return vsphere.VMotionSubmission{}, nil
	}
	r.VMotionBackend = backend

	// Pending -> Preparing -> ShutdownGuest
	for i := 0; i < 2; i++ {
		m = readExecution(t, r, m)
		if _, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment"); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	// Observe ShutdownGuest -> poweredOff -> hands off to post-shutdown CheckRelocate which fails
	m = readExecution(t, r, m)
	if stop, _, err := r.reconcileVMotionAction(context.Background(), m); err != nil || stop {
		t.Fatalf("reconcileVMotionAction: stop=%t err=%v", stop, err)
	}
	m = readExecution(t, r, m)
	_, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment")
	if err == nil {
		t.Fatal("expected post-shutdown CheckRelocate failure")
	}
	m = readExecution(t, r, m)
	if m.Status.NodeMigration.Intervention == nil {
		t.Fatal("post-shutdown CheckRelocate failure did not record intervention")
	}
	if m.Status.NodeMigration.Workers.Nodes[0].State == migrationv1alpha1.NodeMigrationStateAborting {
		t.Fatal("post-shutdown failure must not abort/uncordon a powered-off node")
	}
	if powerOnCalled {
		t.Fatal("post-shutdown failure must never auto-power-on source VM")
	}
}

func TestColdPauseBetweenRelocationAndPowerOnLeavesVMOffUntilResume(t *testing.T) {
	r, m, backend, location, power := newColdVMotionFixture(t, false)
	moveExecutionTestPodsOffWorker(t, r)
	powerOnCalled := false
	backend.shutdownGuest = func(_ context.Context, _, _, id string) (vsphere.VMotionSubmission, error) {
		power[strings.ToLower(id)] = coldTestPowerOff
		return vsphere.VMotionSubmission{State: vsphere.VMotionSubmissionAcknowledged}, nil
	}
	backend.submit = func(_ context.Context, _, _, id string, _ vsphere.VMotionPlacement) (vsphere.VMotionSubmission, error) {
		location[strings.ToLower(id)] = coldTestLocDest
		return acknowledgedRelocation()
	}
	backend.observe = func(_ context.Context, _, _ string) (vsphere.VMotionTaskObservation, error) {
		return vsphere.VMotionTaskObservation{State: vsphere.VMotionTaskSucceeded}, nil
	}
	backend.powerOn = func(_ context.Context, _, _, _ string) (vsphere.VMotionSubmission, error) {
		powerOnCalled = true
		return vsphere.VMotionSubmission{
			State:         vsphere.VMotionSubmissionAcknowledged,
			TaskReference: &vsphere.VMotionTaskReference{OwnerVCenter: executionTestTargetVC, TaskID: "poweron-after-resume"},
		}, nil
	}
	r.VMotionBackend = backend

	// Pending -> Preparing -> ShutdownGuest -> Observe Shutdown -> Submit RelocateVM
	for i := 0; i < 3; i++ {
		m = readExecution(t, r, m)
		if stop, _, err := r.reconcileVMotionAction(context.Background(), m); err != nil {
			t.Fatalf("observe %d: %v", i, err)
		} else if stop {
			continue
		}
		m = readExecution(t, r, m)
		if _, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment"); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
	}

	// Pause BEFORE RelocateVM observation completes.
	m = readExecution(t, r, m)
	m.Spec.State = migrationv1alpha1.MigrationStatePaused
	if err := r.Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	m = readExecution(t, r, m)
	stop, _, err := r.reconcileVMotionAction(context.Background(), m)
	if err != nil || !stop {
		t.Fatalf("paused relocation completion should observe and stop without claiming PowerOnVM: stop=%t err=%v", stop, err)
	}
	m = readExecution(t, r, m)
	if m.Status.NodeMigration.Workers.Nodes[0].RelocationOutcome == nil || m.Status.NodeMigration.Workers.Nodes[0].RelocationOutcome.State != migrationv1alpha1.NodeMigrationOutcomeSucceeded {
		t.Fatalf("relocation completion was not recorded while paused: %+v", m.Status.NodeMigration.Workers.Nodes[0].RelocationOutcome)
	}
	if powerOnCalled {
		t.Fatal("PowerOnVM was called while paused")
	}

	// Resume -> PowerOnVM is now claimed and submitted.
	m.Spec.State = migrationv1alpha1.MigrationStateRunning
	if err := r.Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	m = readExecution(t, r, m)
	stop, _, err = r.reconcileVMotionAction(context.Background(), m)
	if err != nil || stop {
		t.Fatalf("resumed relocation handoff: stop=%t err=%v", stop, err)
	}
	m = readExecution(t, r, m)
	if _, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment"); err != nil {
		t.Fatalf("resumed PowerOnVM: %v", err)
	}
	if !powerOnCalled {
		t.Fatal("PowerOnVM was not called after resume")
	}
}

func TestColdPreShutdownReadinessFailureAbortsCleanlyAndRestoresCordon(t *testing.T) {
	r, m, backend, _, _ := newColdVMotionFixture(t, false)
	moveExecutionTestPodsOffWorker(t, r)
	shutdownCalled := false
	readinessCalls := 0
	backend.checkColdReadiness = func(_ context.Context, _, _, _ string, _ vsphere.VMotionPlacement) error {
		readinessCalls++
		if readinessCalls == 1 {
			return nil // allow Pending -> Preparing
		}
		return fmt.Errorf("checking Cold VMotion readiness: VMware Tools are not running for graceful shutdown")
	}
	backend.shutdownGuest = func(_ context.Context, _, _, _ string) (vsphere.VMotionSubmission, error) {
		shutdownCalled = true
		return vsphere.VMotionSubmission{State: vsphere.VMotionSubmissionAcknowledged}, nil
	}
	r.VMotionBackend = backend

	// Pending -> Preparing
	m = readExecution(t, r, m)
	if _, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment"); err != nil {
		t.Fatalf("pending->preparing: %v", err)
	}
	// Preparing -> Cordon -> Drain -> CheckColdReadiness fails (non-transient) -> Aborting
	m = readExecution(t, r, m)
	if _, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment"); err != nil {
		t.Fatalf("preparing->aborting: %v", err)
	}
	m = readExecution(t, r, m)
	if m.Status.NodeMigration.Workers.Nodes[0].State != migrationv1alpha1.NodeMigrationStateAborting {
		t.Fatalf("state = %q, want Aborting", m.Status.NodeMigration.Workers.Nodes[0].State)
	}
	if shutdownCalled {
		t.Fatal("ShutdownGuest was called despite failed CheckColdReadiness")
	}
	// Aborting -> Failed and scheduling restored
	if _, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment"); err != nil {
		t.Fatalf("aborting->failed: %v", err)
	}
	m = readExecution(t, r, m)
	if m.Status.NodeMigration.Workers.Nodes[0].State != migrationv1alpha1.NodeMigrationStateFailed {
		t.Fatalf("state = %q, want Failed", m.Status.NodeMigration.Workers.Nodes[0].State)
	}
	node, err := r.KubeClient.CoreV1().Nodes().Get(context.Background(), m.Status.NodeMigration.Workers.Nodes[0].Name, metav1.GetOptions{})
	if err != nil || node.Spec.Unschedulable {
		t.Fatalf("worker scheduling not restored after pre-shutdown abort: unschedulable=%t err=%v", node.Spec.Unschedulable, err)
	}
}

func TestColdShutdownTimeoutSetsInterventionAndBlocksRelocate(t *testing.T) {
	r, m, backend, _, _ := newColdVMotionFixture(t, false)
	moveExecutionTestPodsOffWorker(t, r)
	relocateCalled := false
	backend.shutdownGuest = func(_ context.Context, _, _, _ string) (vsphere.VMotionSubmission, error) {
		// VM stays poweredOn (guest ignores ACPI shutdown).
		return vsphere.VMotionSubmission{State: vsphere.VMotionSubmissionAcknowledged}, nil
	}
	backend.submit = func(_ context.Context, _, _, _ string, _ vsphere.VMotionPlacement) (vsphere.VMotionSubmission, error) {
		relocateCalled = true
		return acknowledgedRelocation()
	}
	r.VMotionBackend = backend

	// Pending -> Preparing -> Submit ShutdownGuest
	for i := 0; i < 2; i++ {
		m = readExecution(t, r, m)
		if _, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment"); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	// Expire shutdown deadline.
	m = readExecution(t, r, m)
	expired := metav1.NewTime(time.Now().Add(-time.Minute))
	m.Status.NodeMigration.ActiveAction.Deadline = &expired
	if err := r.Status().Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	m = readExecution(t, r, m)
	stop, _, err := r.reconcileVMotionAction(context.Background(), m)
	if err != nil || !stop {
		t.Fatalf("expired shutdown observe: stop=%t err=%v", stop, err)
	}
	m = readExecution(t, r, m)
	if m.Status.NodeMigration.Intervention == nil {
		t.Fatal("expired shutdown deadline did not set intervention")
	}
	if m.Status.NodeMigration.Workers.Nodes[0].ShutdownOutcome == nil || m.Status.NodeMigration.Workers.Nodes[0].ShutdownOutcome.State != migrationv1alpha1.NodeMigrationOutcomeUnknown {
		t.Fatalf("expired ShutdownOutcome = %+v, want Unknown", m.Status.NodeMigration.Workers.Nodes[0].ShutdownOutcome)
	}
	if _, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment"); err != nil {
		t.Fatalf("reconcileHotWorkers under intervention: %v", err)
	}
	if relocateCalled {
		t.Fatal("Relocate was called after shutdown deadline intervention")
	}
}

func TestColdDestinationInspectFailureBeforePowerOnSetsIntervention(t *testing.T) {
	r, m, backend, location, power := newColdVMotionFixture(t, false)
	moveExecutionTestPodsOffWorker(t, r)
	powerOnCalled := false
	backend.shutdownGuest = func(_ context.Context, _, _, id string) (vsphere.VMotionSubmission, error) {
		power[strings.ToLower(id)] = coldTestPowerOff
		return vsphere.VMotionSubmission{State: vsphere.VMotionSubmissionAcknowledged}, nil
	}
	backend.submit = func(_ context.Context, _, _, id string, _ vsphere.VMotionPlacement) (vsphere.VMotionSubmission, error) {
		location[strings.ToLower(id)] = coldTestLocDest
		return acknowledgedRelocation()
	}
	backend.observe = func(_ context.Context, _, _ string) (vsphere.VMotionTaskObservation, error) {
		return vsphere.VMotionTaskObservation{State: vsphere.VMotionTaskSucceeded}, nil
	}
	backend.powerOn = func(_ context.Context, _, _, _ string) (vsphere.VMotionSubmission, error) {
		powerOnCalled = true
		return vsphere.VMotionSubmission{}, nil
	}
	origInspect := backend.inspect
	backend.inspect = func(ctx context.Context, server, dc, uuid string) (vsphere.VMotionVM, error) {
		vm, err := origInspect(ctx, server, dc, uuid)
		if err != nil {
			return vm, err
		}
		if sameVMotionVCenter(server, executionTestTargetVC) {
			vm.NetworkPaths = []string{"/TargetDC/network/wrong-network"}
		}
		return vm, nil
	}
	r.VMotionBackend = backend

	// Pending -> Preparing -> ShutdownGuest -> Observe -> RelocateVM -> Observe -> Destination inspect fails
	for i := 0; i < 3; i++ {
		m = readExecution(t, r, m)
		if stop, _, err := r.reconcileVMotionAction(context.Background(), m); err != nil {
			t.Fatalf("observe %d: %v", i, err)
		} else if stop {
			continue
		}
		m = readExecution(t, r, m)
		if _, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment"); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
	}
	m = readExecution(t, r, m)
	if stop, _, err := r.reconcileVMotionAction(context.Background(), m); err != nil || stop {
		t.Fatalf("relocate handoff: stop=%t err=%v", stop, err)
	}
	m = readExecution(t, r, m)
	if _, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment"); err == nil {
		t.Fatal("expected destination placement mismatch error before PowerOnVM")
	}
	m = readExecution(t, r, m)
	if m.Status.NodeMigration.Intervention == nil {
		t.Fatal("destination inspect mismatch did not record intervention")
	}
	if powerOnCalled {
		t.Fatal("PowerOnVM was called despite destination placement mismatch")
	}
}

func TestColdPowerOnFailureRetainsSeparateRelocationOutcomeAndRecoversAfterRecheck(t *testing.T) {
	r, m, backend, location, power := newColdVMotionFixture(t, false)
	moveExecutionTestPodsOffWorker(t, r)
	powerOnAttempts := 0
	backend.shutdownGuest = func(_ context.Context, _, _, id string) (vsphere.VMotionSubmission, error) {
		power[strings.ToLower(id)] = coldTestPowerOff
		return vsphere.VMotionSubmission{State: vsphere.VMotionSubmissionAcknowledged}, nil
	}
	backend.submit = func(_ context.Context, _, _, id string, _ vsphere.VMotionPlacement) (vsphere.VMotionSubmission, error) {
		location[strings.ToLower(id)] = coldTestLocDest
		return acknowledgedRelocation()
	}
	backend.powerOn = func(_ context.Context, _, _, id string) (vsphere.VMotionSubmission, error) {
		powerOnAttempts++
		if powerOnAttempts == 2 {
			power[strings.ToLower(id)] = coldTestPowerOn
		}
		return vsphere.VMotionSubmission{
			State:         vsphere.VMotionSubmissionAcknowledged,
			TaskReference: &vsphere.VMotionTaskReference{OwnerVCenter: executionTestTargetVC, TaskID: fmt.Sprintf("poweron-%d", powerOnAttempts)},
		}, nil
	}
	backend.observe = func(_ context.Context, _, taskID string) (vsphere.VMotionTaskObservation, error) {
		if taskID == "poweron-1" {
			return vsphere.VMotionTaskObservation{State: vsphere.VMotionTaskFailed}, nil
		}
		return vsphere.VMotionTaskObservation{State: vsphere.VMotionTaskSucceeded}, nil
	}
	r.VMotionBackend = backend

	// Drive up to PowerOnVM attempt 1 submitted.
	for i := 0; i < 4; i++ {
		m = readExecution(t, r, m)
		if stop, _, err := r.reconcileVMotionAction(context.Background(), m); err != nil {
			t.Fatalf("observe %d: %v", i, err)
		} else if stop {
			continue
		}
		m = readExecution(t, r, m)
		if _, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment"); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
	}

	// Observe poweron-1 -> Failed + Intervention; RelocationOutcome must stay Succeeded.
	m = readExecution(t, r, m)
	stop, _, err := r.reconcileVMotionAction(context.Background(), m)
	if err != nil || !stop {
		t.Fatalf("poweron-1 observe: stop=%t err=%v", stop, err)
	}
	m = readExecution(t, r, m)
	n := m.Status.NodeMigration.Workers.Nodes[0]
	if n.RelocationOutcome == nil || n.RelocationOutcome.State != migrationv1alpha1.NodeMigrationOutcomeSucceeded {
		t.Fatalf("PowerOnVM failure erased RelocationOutcome: %+v", n.RelocationOutcome)
	}
	if n.PowerOnOutcome == nil || n.PowerOnOutcome.State != migrationv1alpha1.NodeMigrationOutcomeFailed {
		t.Fatalf("PowerOnOutcome = %+v, want Failed", n.PowerOnOutcome)
	}
	if m.Status.NodeMigration.Intervention == nil {
		t.Fatal("PowerOnVM failure did not set intervention")
	}

	// Administrator submits action-bound recovery request; verifier confirms Failed inactivity.
	failedActionID := m.Status.NodeMigration.ActiveAction.ActionID
	m.Spec.NodeMigration.RecoveryRequest = &migrationv1alpha1.NodeMigrationRecoveryRequest{
		RequestID:   "recover-poweron-1",
		ExecutionID: m.Status.NodeMigration.ExecutionID,
		ActionID:    failedActionID,
	}
	if err := r.Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	r.VMotionRecoveryCheck = func(context.Context, *migrationv1alpha1.VmwareCloudFoundationMigration) (migrationv1alpha1.NodeMigrationObservationState, error) {
		return migrationv1alpha1.NodeMigrationObservationFailed, nil
	}
	m = readExecution(t, r, m)
	if _, _, err := r.reconcileVMotionAction(context.Background(), m); err != nil {
		t.Fatalf("recovery recheck: %v", err)
	}
	m = readExecution(t, r, m)
	if m.Status.NodeMigration.Intervention != nil || m.Status.NodeMigration.RecoveryAcknowledgement == nil {
		t.Fatalf("recovery acknowledgement did not clear intervention: intervention=%+v ack=%+v", m.Status.NodeMigration.Intervention, m.Status.NodeMigration.RecoveryAcknowledgement)
	}

	// Next reconcile retries PowerOnVM (attempt 2) without replaying ShutdownGuest or RelocateVM.
	stop, _, err = r.reconcileVMotionAction(context.Background(), m)
	if err != nil || stop {
		t.Fatalf("reconcileVMotionAction handoff for retried PowerOnVM: stop=%t err=%v", stop, err)
	}
	if _, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment"); err != nil {
		t.Fatalf("retry PowerOnVM: %v", err)
	}
	if powerOnAttempts != 2 {
		t.Fatalf("powerOnAttempts = %d, want 2", powerOnAttempts)
	}
	// Observe poweron-2 -> Succeeded -> WaitingForNode
	m = readExecution(t, r, m)
	stop, _, err = r.reconcileVMotionAction(context.Background(), m)
	if err != nil || stop {
		t.Fatalf("poweron-2 handoff: stop=%t err=%v", stop, err)
	}
	if _, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment"); err != nil {
		t.Fatalf("recovery after retried PowerOnVM: %v", err)
	}
	m = readExecution(t, r, m)
	if m.Status.NodeMigration.Workers.Nodes[0].State != migrationv1alpha1.NodeMigrationStateWaitingForNode {
		t.Fatalf("state after retried PowerOnVM = %q, want WaitingForNode", m.Status.NodeMigration.Workers.Nodes[0].State)
	}
}

func TestColdShutdownRestartResumesObservationWithoutReplay(t *testing.T) {
	r, m, backend, _, power := newColdVMotionFixture(t, false)
	moveExecutionTestPodsOffWorker(t, r)
	shutdownCalls := 0
	backend.shutdownGuest = func(_ context.Context, _, _, _ string) (vsphere.VMotionSubmission, error) {
		shutdownCalls++
		return vsphere.VMotionSubmission{State: vsphere.VMotionSubmissionAcknowledged}, nil
	}
	r.VMotionBackend = backend

	// Pending -> Preparing -> Submit ShutdownGuest (VM still shutting down).
	for i := 0; i < 2; i++ {
		m = readExecution(t, r, m)
		if _, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment"); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	if shutdownCalls != 1 {
		t.Fatalf("shutdownCalls = %d, want 1", shutdownCalls)
	}

	// Simulate controller restart: fresh reconciler reads persisted ActiveAction (ShutdownGuest).
	restarted := *r
	m = readExecution(t, &restarted, m)
	stop, _, err := restarted.reconcileVMotionAction(context.Background(), m)
	if err != nil || !stop {
		t.Fatalf("restarted observation while poweredOn: stop=%t err=%v", stop, err)
	}
	if shutdownCalls != 1 {
		t.Fatalf("restarted controller replayed ShutdownGuest: calls=%d", shutdownCalls)
	}

	// Advance clock past observation interval and power off VM -> observes Succeeded.
	m = readExecution(t, &restarted, m)
	old := metav1.NewTime(time.Now().Add(-time.Minute))
	m.Status.NodeMigration.ActiveAction.LastObservedAt = &old
	if err := restarted.Status().Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	power[strings.ToLower(m.Status.NodeMigration.Workers.Nodes[0].VMBIOSUUID)] = coldTestPowerOff
	m = readExecution(t, &restarted, m)
	stop, _, err = restarted.reconcileVMotionAction(context.Background(), m)
	if err != nil || stop {
		t.Fatalf("restarted poweredOff handoff: stop=%t err=%v", stop, err)
	}
	if m.Status.NodeMigration.Workers.Nodes[0].ShutdownOutcome == nil || m.Status.NodeMigration.Workers.Nodes[0].ShutdownOutcome.State != migrationv1alpha1.NodeMigrationOutcomeSucceeded {
		t.Fatalf("ShutdownOutcome after restart = %+v, want Succeeded", m.Status.NodeMigration.Workers.Nodes[0].ShutdownOutcome)
	}
	if shutdownCalls != 1 {
		t.Fatalf("shutdownCalls after restart completion = %d, want 1", shutdownCalls)
	}
}

func TestColdCleanupGuardsAcceptCompletedColdNodes(t *testing.T) {
	r, m, backend, location, power := newColdVMotionFixture(t, true)
	for i := range m.Status.NodeMigration.ControlPlane.Nodes {
		n := &m.Status.NodeMigration.ControlPlane.Nodes[i]
		n.State = migrationv1alpha1.NodeMigrationStateSucceeded
		n.ObservedMode = migrationv1alpha1.VMotionModeCold
		location[strings.ToLower(n.VMBIOSUUID)] = coldTestLocDest
		power[strings.ToLower(n.VMBIOSUUID)] = coldTestPowerOn
	}
	m.Status.NodeMigration.ControlPlane.ObservedMode = migrationv1alpha1.VMotionModeCold
	m.Status.NodeMigration.ControlPlane.Succeeded = 3
	m.Status.NodeMigration.ControlPlane.Pending = 0
	if err := r.Status().Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	r.VMotionBackend = backend
	m = readExecution(t, r, m)
	if err := r.validateVMotionCleanupGuards(context.Background(), m, backend); err != nil {
		t.Fatalf("validateVMotionCleanupGuards rejected completed Cold migration: %v", err)
	}
}
