package staticassets

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/openshift/vcf-migration-operator/assets"
)

func TestReconcileCreateFailure(t *testing.T) {
	objects, err := assets.Objects()
	if err != nil {
		t.Fatalf("Objects: %v", err)
	}
	calls := 0
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			calls++
			return fmt.Errorf("permission denied")
		},
	}).Build()
	r := NewReconciler(c, c, objects)
	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err == nil ||
		!strings.Contains(err.Error(), "reconciling static asset ValidatingAdmissionPolicy") {
		t.Fatalf("Reconcile: got %v, want contextual apply failure", err)
	}
	if calls != 1 {
		t.Fatalf("Reconcile: made %d apply calls, want to stop before applying dependent binding", calls)
	}
}

// Exercise real API defaulting and manager startup with no migration CRDs or
// migration CRs. Fake clients do not reproduce API defaulting.
func TestStaticAssetsController(t *testing.T) {
	testEnv := &envtest.Environment{}
	cfg, err := testEnv.Start()
	if err != nil {
		t.Fatalf("Start envtest: %v", err)
	}
	t.Cleanup(func() {
		if err := testEnv.Stop(); err != nil {
			t.Errorf("Stop envtest: %v", err)
		}
	})
	c, err := client.New(cfg, client.Options{})
	if err != nil {
		t.Fatalf("New client: %v", err)
	}
	objects, err := assets.Objects()
	if err != nil {
		t.Fatalf("Objects: %v", err)
	}
	// An unrelated resource kind uses the same controller path, without adding
	// admission-specific logic. No template substitution is required.
	objects = append(objects, &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": "static-test", "namespace": "default"},
		"data":     map[string]interface{}{"managed": "desired"},
	}})
	ctx, cancel := context.WithCancel(context.Background())
	r := NewReconciler(c, c, objects)

	policy := objects[0]
	verifyPolicyAdoption(t, ctx, r, c, policy)

	// Start the manager with no assets left, so only the startup event can
	// trigger initial installation.
	for _, obj := range objects {
		if err := c.Delete(ctx, obj); err != nil {
			t.Fatalf("Delete asset: %v", err)
		}
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatalf("SetupWithManager: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- mgr.Start(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Start manager: %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Error("Start manager: did not stop after cancellation")
		}
	})
	var binding admissionv1.ValidatingAdmissionPolicyBinding
	bindingKey := client.ObjectKeyFromObject(objects[1])
	bindingHasDeny := func() bool {
		return c.Get(ctx, bindingKey, &binding) == nil &&
			binding.Spec.PolicyName == policy.GetName() &&
			slices.Equal(binding.Spec.ValidationActions, []admissionv1.ValidationAction{admissionv1.Deny})
	}
	waitFor(t, func() bool {
		var gotPolicy admissionv1.ValidatingAdmissionPolicy
		var cm corev1.ConfigMap
		return c.Get(ctx, client.ObjectKeyFromObject(policy), &gotPolicy) == nil &&
			c.Get(ctx, client.ObjectKeyFromObject(objects[2]), &cm) == nil &&
			cm.Data["managed"] == "desired" && bindingHasDeny()
	})

	verifyUnchangedReconcile(t, r, c, policy)

	// A real watch event must restore Deny rather than waiting for the timer.
	binding.Spec.ValidationActions = []admissionv1.ValidationAction{admissionv1.Warn}
	if err := c.Update(ctx, &binding); err != nil {
		t.Fatalf("Update binding: %v", err)
	}
	waitFor(t, bindingHasDeny)
	if err := c.Delete(ctx, &binding); err != nil {
		t.Fatalf("Delete binding: %v", err)
	}
	waitFor(t, bindingHasDeny)

	// Removing a field from the next release's asset removes that field
	// from the live object too.
	next := objects[2].DeepCopy()
	next.Object["data"] = map[string]interface{}{"replacement": "new"}
	upgraded := NewReconciler(c, c, []*unstructured.Unstructured{next})
	cancel()
	// Stop the old controller before simulating a different release.
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Start manager: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Start manager: did not stop")
	}
	if _, err := upgraded.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatalf("Reconcile upgrade: %v", err)
	}
	var cm corev1.ConfigMap
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(next), &cm); err != nil {
		t.Fatalf("Get ConfigMap: %v", err)
	}
	if len(cm.Data) != 1 || cm.Data["replacement"] != "new" {
		t.Fatalf("Reconcile upgrade: got data %v", cm.Data)
	}
}

func verifyPolicyAdoption(t *testing.T, ctx context.Context, r *Reconciler, c client.Client, desired *unstructured.Unstructured) {
	t.Helper()
	// Adopt a previously manually installed policy, repairing its configuration
	// while retaining unrelated administrator annotations.
	policy := desired.DeepCopy()
	policy.SetAnnotations(map[string]string{"admin-note": "preserve"})
	if err := unstructured.SetNestedField(policy.Object, "Ignore", "spec", "failurePolicy"); err != nil {
		t.Fatalf("SetNestedField: %v", err)
	}
	if err := c.Create(ctx, policy); err != nil {
		t.Fatalf("Create policy: %v", err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{}); err != nil {
		t.Fatalf("Reconcile existing policy: %v", err)
	}
	var gotPolicy admissionv1.ValidatingAdmissionPolicy
	if err := c.Get(ctx, client.ObjectKeyFromObject(policy), &gotPolicy); err != nil {
		t.Fatalf("Get policy: %v", err)
	}
	if gotPolicy.Annotations["admin-note"] != "preserve" {
		t.Fatal("Reconcile: lost unrelated annotation")
	}
	if gotPolicy.Spec.FailurePolicy == nil || *gotPolicy.Spec.FailurePolicy != admissionv1.Fail {
		t.Fatal("Reconcile: failurePolicy was not restored to Fail")
	}
}

func verifyUnchangedReconcile(t *testing.T, r *Reconciler, c client.Client, policy *unstructured.Unstructured) {
	t.Helper()
	ctx := context.Background()
	got := policy.DeepCopy()
	if err := c.Get(ctx, client.ObjectKeyFromObject(policy), got); err != nil {
		t.Fatalf("Get policy: %v", err)
	}
	version := got.GetResourceVersion()
	result, err := r.Reconcile(ctx, ctrl.Request{})
	if err != nil || result.RequeueAfter != requeueInterval {
		t.Fatalf("Reconcile: got result %v, error %v", result, err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(policy), got); err != nil {
		t.Fatalf("Get policy: %v", err)
	}
	if got.GetResourceVersion() != version {
		t.Fatal("Reconcile: unchanged policy was updated")
	}
}

func TestRequestsForAsset(t *testing.T) {
	objects, err := assets.Objects()
	if err != nil {
		t.Fatalf("Objects: %v", err)
	}
	r := NewReconciler(nil, nil, objects)
	if got := r.requestsForAsset(context.Background(), objects[0]); len(got) != 1 {
		t.Fatalf("requestsForAsset: got %v for managed policy", got)
	}
	unrelated := objects[0].DeepCopy()
	unrelated.SetName("someone-elses-policy")
	if got := r.requestsForAsset(context.Background(), unrelated); len(got) != 0 {
		t.Fatalf("requestsForAsset: got %v for unrelated policy", got)
	}
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	err := wait.PollUntilContextTimeout(context.Background(), 100*time.Millisecond, 10*time.Second, true,
		func(context.Context) (bool, error) {
			return condition(), nil
		})
	if err != nil {
		t.Fatalf("PollUntilContextTimeout: %v", err)
	}
}
