package controller

import (
	"context"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	fakekube "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/vsphere"
)

func TestHotWorkerOrderingAndSerialAdmission(t *testing.T) {
	for _, tt := range []struct {
		name    string
		states  []migrationv1alpha1.NodeMigrationState
		want    string
		blocked bool
	}{
		{name: "sorted pending", states: []migrationv1alpha1.NodeMigrationState{migrationv1alpha1.NodeMigrationStatePending, migrationv1alpha1.NodeMigrationStatePending}, want: "a"},
		{name: "resume active before pending", states: []migrationv1alpha1.NodeMigrationState{migrationv1alpha1.NodeMigrationStatePreparing, migrationv1alpha1.NodeMigrationStatePending}, want: "z"},
		{name: "two active", states: []migrationv1alpha1.NodeMigrationState{migrationv1alpha1.NodeMigrationStateMigrating, migrationv1alpha1.NodeMigrationStateWaitingForNode}, blocked: true},
		{name: "failed worker", states: []migrationv1alpha1.NodeMigrationState{migrationv1alpha1.NodeMigrationStateFailed, migrationv1alpha1.NodeMigrationStatePending}, blocked: true},
		{name: "all complete", states: []migrationv1alpha1.NodeMigrationState{migrationv1alpha1.NodeMigrationStateSucceeded, migrationv1alpha1.NodeMigrationStateSucceeded}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := &migrationv1alpha1.NodeMigrationStatus{Workers: &migrationv1alpha1.RoleMigrationStatus{Nodes: []migrationv1alpha1.NodeMigrationProgress{
				{Name: "z", RequestedMode: migrationv1alpha1.VMotionModeHot, State: tt.states[0]}, {Name: "a", RequestedMode: migrationv1alpha1.VMotionModeHot, State: tt.states[1]},
			}}}
			n, err := nextHotWorker(s)
			got := ""
			if n != nil {
				got = n.Name
			}
			if (err != nil) != tt.blocked || got != tt.want {
				t.Fatalf("nextHotWorker: %q, %v", got, err)
			}
		})
	}
}

func newHotRecoveryFixture(t *testing.T) (*VmwareCloudFoundationMigrationReconciler, *migrationv1alpha1.VmwareCloudFoundationMigration, *executionBackend) {
	t.Helper()
	r, m := newVMotionExecutionFixture(t, interceptor.Funcs{})
	m.Spec.NodeMigration.Workers.VMotion.Mode, m.Spec.NodeMigration.ControlPlane.VMotion.Mode = migrationv1alpha1.VMotionModeHot, migrationv1alpha1.VMotionModeHot
	m.Status.NodeMigration.FrozenPlan.Mode = migrationv1alpha1.VMotionModeHot
	n := &m.Status.NodeMigration.Workers.Nodes[0]
	n.RequestedMode = migrationv1alpha1.VMotionModeHot
	n.OriginalSchedulingState = migrationv1alpha1.NodeMigrationSchedulingStateSchedulable
	n.ShutdownOutcome = nil
	saved := m.Status.DeepCopy()
	if err := r.Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	m.Status = *saved
	if err := r.Status().Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	backend := &executionBackend{submit: func(context.Context) (vsphere.VMotionSubmission, error) { return acknowledgedRelocation() }}
	m = readExecution(t, r, m)
	if err := r.submitVMotionAction(context.Background(), m, executionTestNode, migrationv1alpha1.NodeMigrationActionRelocateVM, backend); err != nil {
		t.Fatal(err)
	}
	m = readExecution(t, r, m)
	m.Status.NodeMigration.ActiveAction.ObservationState = migrationv1alpha1.NodeMigrationObservationSucceeded
	recordVMotionOutcome(m.Status.NodeMigration, metav1.Now())
	if err := r.Status().Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	m = readExecution(t, r, m)
	n = &m.Status.NodeMigration.Workers.Nodes[0]
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: n.Name, UID: n.NodeUID, Labels: map[string]string{"node-role.kubernetes.io/worker": ""}, Annotations: map[string]string{"migration.openshift.io/cordon-owner": executionTestID}},
		Spec: corev1.NodeSpec{ProviderID: n.ProviderID, Unschedulable: true}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
	holder := n.Name
	baseline := metav1.NewMicroTime(time.Now().Add(-time.Minute))
	lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-node-lease", Name: n.Name, UID: "recovery-lease", OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Node", Name: n.Name, UID: n.NodeUID}}}, Spec: coordinationv1.LeaseSpec{HolderIdentity: &holder, RenewTime: &baseline}}
	r.KubeClient = fakekube.NewSimpleClientset(node, lease)
	backend.inspect = func(context.Context, string, string, string) (vsphere.VMotionVM, error) {
		owner := vsphere.VMotionManagedObjectReference{VCenter: executionTestTargetVC, Datacenter: executionTestTargetDC, Type: "ClusterComputeResource", Value: "cluster"}
		return vsphere.VMotionVM{BIOSUUID: n.VMBIOSUUID, InventoryPath: "/TargetDC/vm/worker", PowerState: "poweredOn", Host: "/TargetDC/host/cluster/host",
			ResourcePoolPath: n.TargetResourcePool, ResourcePoolRef: vsphere.VMotionManagedObjectReference{VCenter: executionTestTargetVC, Datacenter: executionTestTargetDC, Type: "ResourcePool", Value: "pool"}, ResourcePoolOwner: owner, HostComputeResourceRef: owner,
			DatastorePaths: []string{n.TargetDatastore}, NetworkPaths: []string{effectiveVMotionNetwork(n.TargetDatacenter, n.TargetNetwork)}}, nil
	}
	return r, m, backend
}

func TestHotWorkerRecoverySurvivesReconcileAndRequiresNewLeaseRenewal(t *testing.T) {
	r, m, backend := newHotRecoveryFixture(t)
	backend.submit = func(context.Context) (vsphere.VMotionSubmission, error) {
		t.Fatal("recovery replayed relocation")
		return vsphere.VMotionSubmission{}, nil
	}
	for i := 0; i < 2; i++ {
		result, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment")
		if err != nil || result.RequeueAfter != 15*time.Second {
			t.Fatalf("reconcileHotWorkers: %+v, %v", result, err)
		}
		m = readExecution(t, r, m)
		if m.Status.NodeMigration.Workers.Nodes[0].State != migrationv1alpha1.NodeMigrationStateWaitingForNode {
			t.Fatal("stale Ready completed worker")
		}
	}
	lease, err := r.KubeClient.CoordinationV1().Leases("kube-node-lease").Get(context.Background(), executionTestNode, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	renewed := metav1.NewMicroTime(time.Now().Add(time.Second))
	lease.Spec.RenewTime = &renewed
	if _, err := r.KubeClient.CoordinationV1().Leases(lease.Namespace).Update(context.Background(), lease, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment"); err != nil {
		t.Fatal(err)
	}
	m = readExecution(t, r, m)
	if m.Status.NodeMigration.Workers.Succeeded != 1 || m.Status.NodeMigration.Workers.Nodes[0].State != migrationv1alpha1.NodeMigrationStateSucceeded {
		t.Fatal("fresh recovery did not complete worker")
	}
	node, err := r.KubeClient.CoreV1().Nodes().Get(context.Background(), executionTestNode, metav1.GetOptions{})
	if err != nil || node.Spec.Unschedulable {
		t.Fatalf("owned cordon not restored: %v", err)
	}
	result, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment")
	if err != nil || !result.IsZero() {
		t.Fatalf("completed worker stage did not finish: %+v, %v", result, err)
	}
}

func TestHotWorkerTerminalActionHandsOffWithoutResubmission(t *testing.T) {
	r, m, backend := newHotRecoveryFixture(t)
	backend.submit = func(context.Context) (vsphere.VMotionSubmission, error) {
		t.Fatal("terminal handoff replayed relocation")
		return vsphere.VMotionSubmission{}, nil
	}
	r.VMotionBackend = backend
	stop, result, err := r.reconcileVMotionAction(context.Background(), m)
	if err != nil || stop || !result.IsZero() {
		t.Fatalf("reconcileVMotionAction did not hand off: stop=%t, result=%+v, error=%v", stop, result, err)
	}
	if len(r.KubeClient.(*fakekube.Clientset).Actions()) != 0 {
		t.Fatal("terminal handoff changed Node scheduling")
	}
}

func TestHotWorkerPauseBlocksRecoveryAndHandoff(t *testing.T) {
	r, m, backend := newHotRecoveryFixture(t)
	if !hotWorkerActionCanAdvance(m, m) {
		t.Fatal("terminal success did not hand off")
	}
	m.Spec.State = migrationv1alpha1.MigrationStatePaused
	if err := r.Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	m = readExecution(t, r, m)
	if hotWorkerActionCanAdvance(m, m) {
		t.Fatal("paused execution handed off")
	}
	if _, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment"); err != nil {
		t.Fatal(err)
	}
	m = readExecution(t, r, m)
	if m.Status.NodeMigration.Workers.Nodes[0].RecoveryStartedAt != nil {
		t.Fatal("pause recorded recovery transition")
	}
	if len(r.KubeClient.(*fakekube.Clientset).Actions()) != 0 {
		t.Fatal("pause accessed or mutated Node scheduling")
	}
}
