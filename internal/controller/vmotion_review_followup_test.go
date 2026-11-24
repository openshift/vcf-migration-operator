package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	"k8s.io/klog/v2"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/vsphere"
)

func TestVMotionReviewCanceledSubmissionPersistsEvidence(t *testing.T) {
	r, m := newVMotionExecutionFixture(t, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	b := &executionBackend{submit: func(context.Context) (vsphere.VMotionSubmission, error) {
		calls++
		cancel()
		return acknowledgedRelocation()
	}}
	if err := r.submitVMotionAction(ctx, m, executionTestNode, migrationv1alpha1.NodeMigrationActionRelocateVM, b); err != nil {
		t.Fatal(err)
	}
	got := readExecution(t, r, m).Status.NodeMigration
	if got.ActiveAction.SubmissionState != migrationv1alpha1.NodeMigrationSubmissionUnknown || got.ActiveAction.TaskReference == nil || got.Intervention == nil || got.ActiveAction.SubmittedAt != nil || calls != 1 {
		t.Fatalf("canceled submission lost uncertain scoped evidence: %+v, calls=%d", got.ActiveAction, calls)
	}
}

func TestVMotionReviewUnacknowledgedErrorRemainsUnknown(t *testing.T) {
	r, m := newVMotionExecutionFixture(t, interceptor.Funcs{})
	b := &executionBackend{submit: func(context.Context) (vsphere.VMotionSubmission, error) {
		return vsphere.VMotionSubmission{}, fmt.Errorf("transport lost after request")
	}}
	m = claimExecution(t, r, m, migrationv1alpha1.NodeMigrationActionRelocateVM, b)
	s := m.Status.NodeMigration
	if s.ActiveAction.ObservationState != migrationv1alpha1.NodeMigrationObservationUnknown || s.Workers.Nodes[0].RelocationOutcome.State != migrationv1alpha1.NodeMigrationOutcomeUnknown || s.Intervention == nil {
		t.Fatalf("unacknowledged request treated as definite failure: %+v", s.ActiveAction)
	}
}

func TestVMotionReviewAuthoritativeActionDisappears(t *testing.T) {
	for _, change := range []string{"replacement UID", "missing status", "missing action"} {
		t.Run(change, func(t *testing.T) {
			r, m := newVMotionExecutionFixture(t, interceptor.Funcs{})
			b := &executionBackend{submit: func(context.Context) (vsphere.VMotionSubmission, error) { return acknowledgedRelocation() }, observe: func(context.Context, string, string) (vsphere.VMotionTaskObservation, error) {
				return vsphere.VMotionTaskObservation{State: vsphere.VMotionTaskSucceeded}, nil
			}}
			m = claimExecution(t, r, m, migrationv1alpha1.NodeMigrationActionRelocateVM, b)
			latest := m.DeepCopy()
			switch change {
			case "replacement UID":
				latest.UID = "replacement"
			case "missing status":
				latest.Status.NodeMigration = nil
			case "missing action":
				latest.Status.NodeMigration.ActiveAction = nil
			}
			reads := 0
			r.APIReader = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				reads++
				if reads == 2 {
					latest.DeepCopyInto(obj.(*migrationv1alpha1.VmwareCloudFoundationMigration))
					return nil
				}
				return c.Get(ctx, key, obj, opts...)
			}})
			r.VMotionBackend = b
			stop, result, err := r.reconcileVMotionAction(context.Background(), m)
			if err != nil || !stop || result.RequeueAfter != vmotionObservationInterval {
				t.Fatalf("stale identity did not stop dispatch: stop=%v result=%+v err=%v", stop, result, err)
			}
		})
	}
}

func TestVMotionReviewObservationLogsDoNotExposeErrors(t *testing.T) {
	for _, kind := range []migrationv1alpha1.NodeMigrationActionKind{migrationv1alpha1.NodeMigrationActionRelocateVM, migrationv1alpha1.NodeMigrationActionShutdownGuest} {
		t.Run(string(kind), func(t *testing.T) {
			r, m := newVMotionExecutionFixture(t, interceptor.Funcs{})
			m = claimExecution(t, r, m, migrationv1alpha1.NodeMigrationActionRelocateVM, &executionBackend{submit: func(context.Context) (vsphere.VMotionSubmission, error) { return acknowledgedRelocation() }})
			m.Status.NodeMigration.ActiveAction.Kind = kind
			var logs strings.Builder
			logger := funcr.New(func(prefix, args string) { logs.WriteString(prefix + args) }, funcr.Options{Verbosity: 2})
			ctx := klog.NewContext(context.Background(), logger)
			backendErr := fmt.Errorf("https://user:secret@vcenter.example.com")
			b := &executionBackend{
				observe: func(context.Context, string, string) (vsphere.VMotionTaskObservation, error) {
					return vsphere.VMotionTaskObservation{}, backendErr
				},
				inspect: func(context.Context, string, string, string) (vsphere.VMotionVM, error) {
					return vsphere.VMotionVM{}, backendErr
				},
			}
			state, _ := observeVMotionBackend(ctx, m, b)
			if state != migrationv1alpha1.NodeMigrationObservationUnknown || strings.Contains(logs.String(), "secret") || !strings.Contains(logs.String(), m.Status.NodeMigration.ActiveAction.ActionID) || !strings.Contains(logs.String(), "backendReadFailed") {
				t.Fatalf("unsafe or missing observation log: %s", logs.String())
			}
		})
	}
}

func TestVMotionReviewDeletionChecksAuthoritativeState(t *testing.T) {
	r, m := newVMotionExecutionFixture(t, interceptor.Funcs{})
	m.Finalizers = []string{migrationv1alpha1.FinalizerName}
	m.DeletionTimestamp = &metav1.Time{Time: metav1.Now().Time}
	m.Status.CompletionTime = &metav1.Time{Time: metav1.Now().Time}
	m.Status.Conditions = []metav1.Condition{{Type: migrationv1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: "Complete", LastTransitionTime: metav1.Now()}}
	var err error
	m.Status.CompletionSpecHash, err = completionSpecHash(m.Spec)
	if err != nil {
		t.Fatal(err)
	}
	stale := fake.NewClientBuilder().WithScheme(r.Client.Scheme()).WithObjects(m).WithStatusSubresource(m).Build()
	live := m.DeepCopy()
	live.Status.NodeMigration.Intervention = &migrationv1alpha1.NodeMigrationIntervention{Reason: "outstanding evidence"}
	r.Client = stale
	r.APIReader = fake.NewClientBuilder().WithScheme(stale.Scheme()).WithObjects(live).WithStatusSubresource(live).Build()
	storage := &fakeStorageController{}
	r.StorageController = storage
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(m)}); err != nil {
		t.Fatal(err)
	}
	if storage.cleanupCalls != 0 {
		t.Fatal("released storage plans using stale completion")
	}
}
