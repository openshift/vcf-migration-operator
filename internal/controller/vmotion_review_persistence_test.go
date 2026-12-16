package controller

import (
	"context"
	"reflect"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	fakekube "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
)

func TestVMotionReconcilePersistsLegacyDatacenters(t *testing.T) {
	h := newVMotionPlanHarness(t)
	h.reconcileUntilFrozen(t)
	want := h.migration.Status.NodeMigration.DeepCopy()
	for _, role := range []*migrationv1alpha1.RoleMigrationStatus{h.migration.Status.NodeMigration.Workers, h.migration.Status.NodeMigration.ControlPlane} {
		if role == nil {
			continue
		}
		for i := range role.Nodes {
			role.Nodes[i].TargetDatacenter = ""
		}
	}
	if err := h.apiClient.Status().Update(context.Background(), h.migration); err != nil {
		t.Fatal(err)
	}
	h.reconcile(t)
	if !reflect.DeepEqual(want, h.migration.Status.NodeMigration) {
		t.Fatalf("stored plan after reconcile = %+v, want validated legacy datacenters restored", h.migration.Status.NodeMigration)
	}
}

func TestMergeNodeMigrationPlanPreservesConcurrentProgress(t *testing.T) {
	for _, field := range []string{"progress", "object identity", "object generation", "execution", "fingerprint", "node identity", "datacenter", "role"} {
		t.Run(field, func(t *testing.T) {
			_, m, _ := newHotRecoveryFixture(t)
			base := *m.Status.DeepCopy()
			base.NodeMigration.Workers.Nodes[0].TargetDatacenter = ""
			latest := m.DeepCopy()
			latest.Status = *base.DeepCopy()
			latest.Status.NodeMigration.Workers.Nodes[0].Message = "concurrent progress"
			switch field {
			case "object identity":
				latest.UID = "recreated-migration"
			case "object generation":
				latest.Generation++
			case "execution":
				latest.Status.NodeMigration.ExecutionID = "new-execution-id"
			case "fingerprint":
				latest.Status.NodeMigration.PlanFingerprint = "changed-plan-fingerprint"
			case "node identity":
				latest.Status.NodeMigration.Workers.Nodes[0].NodeUID = "replacement-node-uid"
			case "datacenter":
				latest.Status.NodeMigration.Workers.Nodes[0].TargetDatacenter = "other-datacenter"
			case "role":
				latest.Status.NodeMigration.ControlPlane = latest.Status.NodeMigration.Workers
				latest.Status.NodeMigration.Workers = nil
			}
			want := latest.Status.NodeMigration.DeepCopy()
			if field == "progress" {
				want.Workers.Nodes[0].TargetDatacenter = m.Status.NodeMigration.Workers.Nodes[0].TargetDatacenter
			}
			if got := mergeNodeMigrationPlan(m, latest, base); got != (field == "progress") {
				t.Fatalf("mergeNodeMigrationPlan = %v", got)
			}
			if !reflect.DeepEqual(want, latest.Status.NodeMigration) {
				t.Fatal("merge replaced progress or changed a mismatching plan")
			}
		})
	}
}

func TestVMotionPriorAcknowledgementDoesNotHideCurrentRefusal(t *testing.T) {
	r, m, _ := newHotRecoveryFixture(t)
	request := &migrationv1alpha1.NodeMigrationRecoveryRequest{RequestID: executionTestRecoveryID, ExecutionID: m.Status.NodeMigration.ExecutionID, ActionID: "prior-action"}
	m.Spec.NodeMigration.RecoveryRequest = request
	if err := r.Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	m = readExecution(t, r, m)
	m.Status.NodeMigration.RecoveryAcknowledgement = &migrationv1alpha1.NodeMigrationRecoveryAcknowledgement{RequestID: request.RequestID, ExecutionID: request.ExecutionID, ActionID: request.ActionID, ConsumedAt: metav1.Now()}
	m.Status.Conditions = []metav1.Condition{{Type: vmotionRecoveryCondition, Status: metav1.ConditionTrue, Reason: "RecoveryVerified", Message: "prior action verified", LastTransitionTime: metav1.Now()}}
	if err := r.Status().Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if err := r.recordBlockedVMotionRecovery(context.Background(), m, "request names prior action"); err != nil {
		t.Fatal(err)
	}
	got := readExecution(t, r, m)
	if len(got.Status.Conditions) != 1 || got.Status.Conditions[0].Status != metav1.ConditionFalse || got.Status.Conditions[0].Reason != vmotionRecoveryBlockedReason {
		t.Fatal("prior acknowledgement suppressed current refusal")
	}
}

func TestHotWorkerRecoveryExpiresAcrossObservations(t *testing.T) {
	for _, stage := range []string{"before restoration", "before success"} {
		t.Run(stage, func(t *testing.T) {
			ctx := context.Background()
			r, m, backend := newHotRecoveryFixture(t)
			// Establish the independent recovery boundary and post-placement Lease baseline.
			for range 2 {
				if err := r.recoverHotWorker(ctx, m, &m.Status.NodeMigration.Workers.Nodes[0], backend); err != nil {
					t.Fatal(err)
				}
				m = readExecution(t, r, m)
			}
			n := &m.Status.NodeMigration.Workers.Nodes[0]
			lease, err := r.KubeClient.CoordinationV1().Leases("kube-node-lease").Get(ctx, n.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			renew := metav1.NewMicroTime(time.Now().Add(time.Second))
			lease.Spec.RenewTime = &renew
			if _, err := r.KubeClient.CoordinationV1().Leases("kube-node-lease").Update(ctx, lease, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			expired := false
			expire := func() {
				// Move the boundary instead of sleeping; keep expected and persisted status identical.
				past := metav1.NewMicroTime(time.Now().Add(-vmotionActionTimeout - time.Second))
				n.RecoveryStartedAt = &past
				if err := r.Status().Update(ctx, m); err != nil {
					t.Fatal(err)
				}
				expired = true
			}
			k := r.KubeClient.(*fakekube.Clientset)
			if stage == "before restoration" {
				k.PrependReactor("get", "leases", func(ktesting.Action) (bool, runtime.Object, error) { expire(); return false, nil, nil })
			} else {
				reads := 0
				k.PrependReactor("get", "nodes", func(ktesting.Action) (bool, runtime.Object, error) {
					reads++
					if reads == 3 {
						expire()
					}
					return false, nil, nil
				})
			}
			if err := r.recoverHotWorker(ctx, m, n, backend); err != nil {
				t.Fatal(err)
			}
			got := readExecution(t, r, m)
			if !expired || got.Status.NodeMigration.Intervention == nil || got.Status.NodeMigration.Workers.Nodes[0].State == migrationv1alpha1.NodeMigrationStateSucceeded {
				t.Fatal("late recovery escaped intervention")
			}
			node, err := k.CoreV1().Nodes().Get(ctx, n.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if stage == "before restoration" && !node.Spec.Unschedulable {
				t.Fatal("expired recovery restored scheduling")
			}
		})
	}
}

func TestHotWorkerRecoveryReReadsLeaseAfterRestoreScheduling(t *testing.T) {
	ctx := context.Background()
	r, m, backend := newHotRecoveryFixture(t)
	for range 2 {
		if err := r.recoverHotWorker(ctx, m, &m.Status.NodeMigration.Workers.Nodes[0], backend); err != nil {
			t.Fatal(err)
		}
		m = readExecution(t, r, m)
	}
	n := &m.Status.NodeMigration.Workers.Nodes[0]
	lease, err := r.KubeClient.CoordinationV1().Leases("kube-node-lease").Get(ctx, n.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	renew := metav1.NewMicroTime(time.Now().Add(time.Second))
	lease.Spec.RenewTime = &renew
	if _, err := r.KubeClient.CoordinationV1().Leases("kube-node-lease").Update(ctx, lease, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	// Replace Lease UID right after RestoreReadyScheduling updates the node.
	// Use a "get" reactor on leases (which fires after the update) and modify
	// the tracker directly to avoid re-entering client-go's non-reentrant Fake lock.
	k := r.KubeClient.(*fakekube.Clientset)
	updatedNode := false
	k.PrependReactor("update", "nodes", func(ktesting.Action) (bool, runtime.Object, error) {
		updatedNode = true
		return false, nil, nil
	})
	k.PrependReactor("get", "leases", func(ktesting.Action) (bool, runtime.Object, error) {
		if !updatedNode {
			return false, nil, nil
		}
		replacedLease := lease.DeepCopy()
		replacedLease.UID = "replaced-lease-uid"
		return true, replacedLease, nil
	})

	err = r.recoverHotWorker(ctx, m, n, backend)
	if err == nil {
		got := readExecution(t, r, m)
		if got.Status.NodeMigration.Workers.Nodes[0].State == migrationv1alpha1.NodeMigrationStateSucceeded {
			t.Fatal("recoverHotWorker recorded Succeeded after Lease was replaced during RestoreReadyScheduling")
		}
		t.Fatal("recoverHotWorker returned nil error after Lease UID changed")
	}
}
