package controller

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	fakekube "k8s.io/client-go/kubernetes/fake"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/execution"
	"github.com/openshift/vcf-migration-operator/internal/vsphere"
)

func TestHotWorkersBlockControlPlaneWorkInFlight(t *testing.T) {
	s := &migrationv1alpha1.NodeMigrationStatus{
		Workers:      &migrationv1alpha1.RoleMigrationStatus{Nodes: []migrationv1alpha1.NodeMigrationProgress{{Name: "pending-worker", RequestedMode: migrationv1alpha1.VMotionModeHot, State: migrationv1alpha1.NodeMigrationStatePending}}},
		ControlPlane: &migrationv1alpha1.RoleMigrationStatus{Nodes: []migrationv1alpha1.NodeMigrationProgress{{Name: "active-control-plane", State: migrationv1alpha1.NodeMigrationStatePreparing}}},
	}
	if _, err := nextHotWorker(s); err == nil {
		t.Fatal("worker selected while control-plane preparation is in flight")
	}
}

func TestHotWorkerPermissionRejectsConcurrentProgress(t *testing.T) {
	r, m, _ := newHotRecoveryFixture(t)
	guard := r.hotWorkerContext(context.Background(), m)
	if err := execution.Check(guard); err != nil {
		t.Fatal(err)
	}
	latest := readExecution(t, r, m)
	latest.Status.NodeMigration.Workers.Nodes[0].State = migrationv1alpha1.NodeMigrationStateWaitingForNode
	if err := r.Status().Update(context.Background(), latest); err != nil {
		t.Fatal(err)
	}
	if err := execution.Check(guard); err == nil {
		t.Fatal("stale workflow retained mutation permission")
	}
}

func TestHotWorkerCannotDisruptWithoutAdmissionClients(t *testing.T) {
	r, m, backend := newHotRecoveryFixture(t)
	m.Status.NodeMigration.ActiveAction = nil
	n := &m.Status.NodeMigration.Workers.Nodes[0]
	n.State = migrationv1alpha1.NodeMigrationStatePreparing
	n.RelocationOutcome = nil
	if err := r.Status().Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	m = readExecution(t, r, m)
	if _, err := r.reconcileHotWorkers(context.Background(), m, backend, "", ""); err != nil {
		t.Fatal(err)
	}
	m = readExecution(t, r, m)
	if got := m.Status.NodeMigration.Workers.Nodes[0].State; got != migrationv1alpha1.NodeMigrationStateAborting {
		t.Fatalf("worker state = %s, want Aborting", got)
	}
	if len(r.KubeClient.(*fakekube.Clientset).Actions()) != 0 {
		t.Fatal("worker admission failure reached Kubernetes disruption")
	}
}

func TestHotWorkerUnknownActionCannotReplay(t *testing.T) {
	r, m, backend := newHotRecoveryFixture(t)
	s := m.Status.NodeMigration
	s.ActiveAction.ObservationState = migrationv1alpha1.NodeMigrationObservationUnknown
	s.Workers.Nodes[0].RelocationOutcome.State = migrationv1alpha1.NodeMigrationOutcomeUnknown
	if err := r.Status().Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	m = readExecution(t, r, m)
	backend.submit = func(context.Context) (vsphere.VMotionSubmission, error) {
		t.Fatal("unknown action replayed")
		return vsphere.VMotionSubmission{}, nil
	}
	backend.observe = func(context.Context, string, string) (vsphere.VMotionTaskObservation, error) {
		return vsphere.VMotionTaskObservation{State: vsphere.VMotionTaskRunning}, nil
	}
	if _, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment"); err != nil {
		t.Fatal(err)
	}
	if len(r.KubeClient.(*fakekube.Clientset).Actions()) != 0 {
		t.Fatal("unknown action changed scheduling")
	}
}

func TestHotWorkerRecoveryDeadlinePersistsIntervention(t *testing.T) {
	r, m, backend := newHotRecoveryFixture(t)
	if _, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment"); err != nil {
		t.Fatal(err)
	}
	m = readExecution(t, r, m)
	expired := metav1.NewMicroTime(time.Now().Add(-7 * time.Hour))
	m.Status.NodeMigration.Workers.Nodes[0].RecoveryStartedAt = &expired
	if err := r.Status().Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if _, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment"); err != nil {
		t.Fatal(err)
	}
	m = readExecution(t, r, m)
	if m.Status.NodeMigration.Intervention == nil || m.Status.NodeMigration.Intervention.ActionID != m.Status.NodeMigration.ActiveAction.ActionID {
		t.Fatal("recovery timeout did not persist action-bound intervention")
	}
	node, err := r.KubeClient.CoreV1().Nodes().Get(context.Background(), executionTestNode, metav1.GetOptions{})
	if err != nil || !node.Spec.Unschedulable {
		t.Fatalf("expired recovery restored scheduling: %v", err)
	}
}

func TestHotWorkerFeasibilityAllowsWarningsAndBlocksErrors(t *testing.T) {
	for _, tt := range []struct {
		name     string
		findings []vsphere.VMotionFinding
		wantErr  bool
	}{
		{name: "no findings"},
		{name: "warning finding only", findings: []vsphere.VMotionFinding{{Severity: "Warning", Message: "non-fatal compatibility warning"}}},
		{name: "error finding blocks", findings: []vsphere.VMotionFinding{{Severity: "Error", Message: "fatal compatibility error"}}, wantErr: true},
		{name: "unknown severity blocks", findings: []vsphere.VMotionFinding{{Severity: "unknown", Message: "unrecognized"}}, wantErr: true},
		{name: "warning plus error blocks", findings: []vsphere.VMotionFinding{{Severity: "Warning", Message: "warn"}, {Severity: "Error", Message: "fatal"}}, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := evaluateVMotionCheckFindings(context.Background(), executionTestNode, tt.findings)
			if (err != nil) != tt.wantErr {
				t.Fatalf("evaluateVMotionCheckFindings(%+v) = %v, wantErr=%t", tt.findings, err, tt.wantErr)
			}
		})
	}
}

func TestHotWorkerRecoveryRejectsLeaseReplacement(t *testing.T) {
	r, m, backend := newHotRecoveryFixture(t)
	for range 2 {
		if _, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment"); err != nil {
			t.Fatal(err)
		}
		m = readExecution(t, r, m)
	}
	leases := r.KubeClient.CoordinationV1().Leases("kube-node-lease")
	lease, err := leases.Get(context.Background(), executionTestNode, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := leases.Delete(context.Background(), lease.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	lease.ResourceVersion = ""
	lease.UID = "new-recovery-lease"
	if _, err := leases.Create(context.Background(), lease, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment"); err == nil {
		t.Fatal("replaced Lease established continuity")
	}
	m = readExecution(t, r, m)
	if m.Status.NodeMigration.Workers.Nodes[0].State != migrationv1alpha1.NodeMigrationStateWaitingForNode {
		t.Fatal("replaced Lease completed recovery")
	}
}
