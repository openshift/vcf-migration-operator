// Package staticassets maintains operator installation resources independently
// of migration custom resources.
package staticassets

import (
	"context"
	"fmt"
	"maps"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

const (
	fieldOwner      = "vcf-migration-operator-static-assets"
	requeueInterval = 3 * time.Minute
)

// Reconciler installs and repairs embedded assets, including before a migration
// exists. Static assets are operator-owned configuration; reconciliation replaces
// their configuration while preserving live metadata and status.
type Reconciler struct {
	client  client.Client
	reader  client.Reader
	objects []*unstructured.Unstructured
}

// NewReconciler constructs a reconciler. The reader should bypass the cache to
// fetch the latest resource version and metadata before updating an asset.
func NewReconciler(c client.Client, reader client.Reader, objects []*unstructured.Unstructured) *Reconciler {
	copies := make([]*unstructured.Unstructured, 0, len(objects))
	for _, obj := range objects {
		copies = append(copies, obj.DeepCopy())
	}
	return &Reconciler{client: c, reader: reader, objects: copies}
}

// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,verbs=create;list;watch
// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,resourceNames=storage-planning.migration.openshift.io,verbs=get;update

// Reconcile applies all assets in dependency order and periodically verifies
// them even if a watch event was missed. Errors use the controller's retry queue.
// No migration resource or owner reference is required.
func (r *Reconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	for _, desired := range r.objects {
		obj := desired.DeepCopy()
		if err := r.ensureAsset(ctx, obj); err != nil {
			return ctrl.Result{}, fmt.Errorf("reconciling static asset %s %s: %w", obj.GetKind(), obj.GetName(), err)
		}
	}
	klog.FromContext(ctx).V(2).Info("static assets reconciled", "count", len(r.objects))
	return ctrl.Result{RequeueAfter: requeueInterval}, nil
}

func (r *Reconciler) ensureAsset(ctx context.Context, desired *unstructured.Unstructured) error {
	current := &unstructured.Unstructured{}
	current.SetGroupVersionKind(desired.GroupVersionKind())
	err := r.reader.Get(ctx, client.ObjectKeyFromObject(desired), current)
	if apierrors.IsNotFound(err) {
		return r.client.Create(ctx, desired, client.FieldOwner(fieldOwner))
	}
	if err != nil {
		return err
	}
	// Preserve resourceVersion, administrator metadata, and API-maintained
	// status. Replace the configuration rather than merging lists: an extra
	// matchCondition could otherwise disable admission enforcement.
	labels := mergeMetadata(current.GetLabels(), desired.GetLabels())
	annotations := mergeMetadata(current.GetAnnotations(), desired.GetAnnotations())
	desired.Object["metadata"] = current.DeepCopy().Object["metadata"]
	desired.SetLabels(labels)
	desired.SetAnnotations(annotations)
	if status, ok := current.Object["status"]; ok {
		desired.Object["status"] = status
	}
	return r.client.Update(ctx, desired, client.FieldOwner(fieldOwner))
}

func mergeMetadata(current, desired map[string]string) map[string]string {
	if current == nil {
		return maps.Clone(desired)
	}
	maps.Copy(current, desired)
	return current
}

// SetupWithManager registers a leader-elected controller, seeds its queue at
// startup, and watches each asset kind for deletion and configuration changes.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	if len(r.objects) == 0 {
		return fmt.Errorf("setting up static assets controller: no assets supplied")
	}
	events := make(chan event.GenericEvent, 1)
	events <- event.GenericEvent{Object: r.objects[0].DeepCopy()}
	eventHandler := handler.EnqueueRequestsFromMapFunc(r.requestsForAsset)
	bldr := ctrl.NewControllerManagedBy(mgr).
		Named("static-assets").
		WatchesRawSource(source.Channel(events, eventHandler))
	watched := make(map[schema.GroupVersionKind]bool)
	for _, obj := range r.objects {
		gvk := obj.GroupVersionKind()
		if watched[gvk] {
			continue
		}
		watched[gvk] = true
		bldr = bldr.Watches(obj.DeepCopy(), eventHandler)
	}
	return bldr.Complete(r)
}

func (r *Reconciler) requestsForAsset(_ context.Context, obj client.Object) []reconcile.Request {
	for _, desired := range r.objects {
		if obj.GetObjectKind().GroupVersionKind() == desired.GroupVersionKind() &&
			client.ObjectKeyFromObject(obj) == client.ObjectKeyFromObject(desired) {
			return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: "static-assets"}}}
		}
	}
	return nil
}
