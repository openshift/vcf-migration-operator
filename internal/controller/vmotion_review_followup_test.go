package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/vsphere"
)

func TestVMotionLegacyDatacenterRequiresMatchingFrozenPlan(t *testing.T) {
	_, m := newVMotionExecutionFixture(t, interceptor.Funcs{})
	candidate := m.Status.NodeMigration.DeepCopy()
	legacy := candidate.DeepCopy()
	legacy.Workers.Nodes[0].TargetDatacenter = ""
	if err := validateVMotionPlanStability(legacy, candidate); err != nil {
		t.Fatal(err)
	}
	legacy.PlanFingerprint = "changed-fingerprint"
	if err := validateVMotionPlanStability(legacy, candidate); err == nil {
		t.Fatal("legacy backfill accepted changed fingerprint")
	}
	legacy = candidate.DeepCopy()
	legacy.Workers.Nodes[0].TargetDatacenter = "different-datacenter"
	if err := validateVMotionPlanStability(legacy, candidate); err == nil {
		t.Fatal("nonempty destination drift accepted")
	}
}

func TestVMotionStaleRefusalPreservesConsumedRecovery(t *testing.T) {
	r, m, _ := newHotRecoveryFixture(t)
	a := m.Status.NodeMigration.ActiveAction
	request := &migrationv1alpha1.NodeMigrationRecoveryRequest{RequestID: executionTestRecoveryID, ExecutionID: a.ExecutionID, ActionID: a.ActionID}
	m.Spec.NodeMigration.RecoveryRequest = request
	if err := r.Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	expected := readExecution(t, r, m)
	latest := expected.DeepCopy()
	latest.Status.NodeMigration.RecoveryAcknowledgement = &migrationv1alpha1.NodeMigrationRecoveryAcknowledgement{RequestID: request.RequestID, ExecutionID: request.ExecutionID, ActionID: request.ActionID, ConsumedAt: metav1.Now()}
	latest.Status.Conditions = []metav1.Condition{{Type: vmotionRecoveryCondition, Status: metav1.ConditionTrue, Reason: "RecoveryVerified", Message: "verified", LastTransitionTime: metav1.Now()}}
	if err := r.Status().Update(context.Background(), latest); err != nil {
		t.Fatal(err)
	}
	if err := r.recordBlockedVMotionRecovery(context.Background(), expected, "stale refusal"); err != nil {
		t.Fatal(err)
	}
	got := readExecution(t, r, m)
	if len(got.Status.Conditions) != 1 || got.Status.Conditions[0].Status != metav1.ConditionTrue {
		t.Fatal("stale refusal replaced verified recovery")
	}
}

func TestVMotionSubmissionPersistsAfterMutationContextCancellation(t *testing.T) {
	returned := false
	r, m := newVMotionExecutionFixture(t, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if returned && ctx.Err() != nil {
			return ctx.Err()
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	backend := &executionBackend{submit: func(context.Context) (vsphere.VMotionSubmission, error) {
		calls++
		returned = true
		cancel()
		return acknowledgedRelocation()
	}}
	if err := r.submitVMotionAction(ctx, m, executionTestNode, migrationv1alpha1.NodeMigrationActionRelocateVM, backend); err != nil {
		t.Fatal(err)
	}
	got := readExecution(t, r, m)
	if calls != 1 || got.Status.NodeMigration.ActiveAction.TaskReference == nil {
		t.Fatal("accepted task identity was lost or mutation replayed")
	}
}

func TestHotRecoveryStartPrecisionSurvivesJSON(t *testing.T) {
	r, m, _ := newHotRecoveryFixture(t)
	n := m.Status.NodeMigration.Workers.Nodes[0]
	start := time.Date(2026, 12, 4, 10, 0, 1, 800000000, time.UTC)
	boundary := metav1.NewMicroTime(start)
	baseline := metav1.NewMicroTime(start.Add(-time.Second))
	n.RecoveryStartedAt = &boundary
	n.RecoveryLeaseRenewTime = &baseline
	n.RecoveryLeaseUID = "recovery-lease"
	data, err := json.Marshal(n)
	if err != nil {
		t.Fatal(err)
	}
	var stored migrationv1alpha1.NodeMigrationProgress
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	node, err := r.KubeClient.CoreV1().Nodes().Get(context.Background(), n.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	lease, err := r.KubeClient.CoordinationV1().Leases("kube-node-lease").Get(context.Background(), n.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, delta := range []time.Duration{-600 * time.Millisecond, 100 * time.Millisecond} {
		renewed := metav1.NewMicroTime(start.Add(delta))
		lease.Spec.RenewTime = &renewed
		ready, err := hotWorkerRecovered(&stored, node, lease)
		if err != nil || ready != (delta > 0) {
			t.Fatalf("hotWorkerRecovered: delta=%s ready=%t error=%v", delta, ready, err)
		}
	}
}

func TestHotWorkerAbortRestoresThenStops(t *testing.T) {
	r, m, backend := newHotRecoveryFixture(t)
	m.Status.NodeMigration.ActiveAction = nil
	n := &m.Status.NodeMigration.Workers.Nodes[0]
	n.RelocationOutcome = nil
	n.State = migrationv1alpha1.NodeMigrationStateAborting
	if err := r.Status().Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if _, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment"); err != nil {
		t.Fatal(err)
	}
	m = readExecution(t, r, m)
	if m.Status.NodeMigration.Workers.Nodes[0].State != migrationv1alpha1.NodeMigrationStateFailed {
		t.Fatal("aborted worker did not stop")
	}
	if _, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment"); err == nil {
		t.Fatal("failed abort automatically retried")
	}
	node, err := r.KubeClient.CoreV1().Nodes().Get(context.Background(), executionTestNode, metav1.GetOptions{})
	if err != nil || node.Spec.Unschedulable {
		t.Fatalf("abort failed to restore owned scheduling: %v", err)
	}
}

func TestHotWorkerDeadlinePrecedesUnavailableDestination(t *testing.T) {
	r, m, backend := newHotRecoveryFixture(t)
	started := metav1.NewMicroTime(time.Now().Add(-7 * time.Hour))
	m.Status.NodeMigration.Workers.Nodes[0].RecoveryStartedAt = &started
	if err := r.Status().Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	backend.inspect = func(context.Context, string, string, string) (vsphere.VMotionVM, error) {
		t.Error("expired recovery attempted destination lookup")
		return vsphere.VMotionVM{}, fmt.Errorf("destination unavailable")
	}
	if _, err := r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment"); err != nil {
		t.Fatal(err)
	}
	if readExecution(t, r, m).Status.NodeMigration.Intervention == nil {
		t.Fatal("deadline did not persist intervention")
	}
}

func TestMCOCheckpointWaitsAndRecoversWithoutRevisionChange(t *testing.T) {
	r, kube, _, m := msEnv(t)
	if err := kube.CoreV1().Pods(mcoNamespace).Delete(context.Background(), mcoPodPrefix+"fixture", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.checkpointConsumerReload(context.Background(), m); err == nil {
		t.Fatal("empty MCO checkpoint was accepted")
	}
	if m.Annotations[preparationAnnotation] != "" {
		t.Fatal("incomplete checkpoint persisted")
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: mcoNamespace, Name: mcoPodPrefix + "later", UID: "later-mco"}}
	if _, err := kube.CoreV1().Pods(mcoNamespace).Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	checkpoint, err := r.checkpointConsumerReload(context.Background(), m)
	if err != nil || !hasMCOCheckpoint(checkpoint) {
		t.Fatalf("late MCO snapshot did not recover: %+v, %v", checkpoint, err)
	}
}
