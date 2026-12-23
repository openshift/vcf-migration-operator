package openshift

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/openshift/vcf-migration-operator/internal/execution"
)

const nodeCordonOwnerAnnotation = "migration.openshift.io/cordon-owner"

// NodeMigrationManager performs UID-bound scheduling changes and PDB-respecting
// eviction. It never deletes workload pods directly or forces drain completion.
type NodeMigrationManager struct{ client kubernetes.Interface }

// NewNodeMigrationManager constructs a manager; callers must install a current
// execution permission check on the context before permitting mutations.
func NewNodeMigrationManager(client kubernetes.Interface) *NodeMigrationManager {
	return &NodeMigrationManager{client: client}
}

func (n *NodeMigrationManager) node(ctx context.Context, name string, uid types.UID) (*corev1.Node, error) {
	if name == "" || uid == "" {
		return nil, fmt.Errorf("reading migration Node: frozen name and UID are required")
	}
	node, err := n.client.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("reading migration Node %q: %w", name, err)
	}
	if node.UID != uid || node.DeletionTimestamp != nil {
		return nil, fmt.Errorf("reading migration Node %q: identity changed or Node is terminating", name)
	}
	return node, nil
}

// Cordon records ownership atomically with the scheduling change. An already
// cordoned Node is never adopted, including one cordoned after planning.
func (n *NodeMigrationManager) Cordon(ctx context.Context, name string, uid types.UID, owner string) error {
	if owner == "" {
		return fmt.Errorf("cordoning migration Node: execution ownership is required")
	}
	node, err := n.node(ctx, name, uid)
	if err != nil {
		return err
	}
	if existing := node.Annotations[nodeCordonOwnerAnnotation]; existing != "" && existing != owner {
		return fmt.Errorf("cordoning migration Node %q: another execution owns scheduling", name)
	}
	if node.Spec.Unschedulable {
		return nil
	}
	if node.Annotations == nil {
		node.Annotations = make(map[string]string)
	}
	node.Annotations[nodeCordonOwnerAnnotation] = owner
	node.Spec.Unschedulable = true
	if err := execution.Check(ctx); err != nil {
		return err
	}
	if _, err := n.client.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("cordoning migration Node %q: %w", name, err)
	}
	return nil
}

// RestoreScheduling removes only this execution's cordon. originallySchedulable
// must come from the frozen plan; pre-existing cordons are never restored.
func (n *NodeMigrationManager) RestoreScheduling(ctx context.Context, name string, uid types.UID, owner string, originallySchedulable bool) error {
	return n.restoreScheduling(ctx, name, uid, owner, originallySchedulable, false)
}

// RestoreReadyScheduling requires current Ready evidence before restoring an
// owned cordon, including when scheduling was already restored on a prior pass.
func (n *NodeMigrationManager) RestoreReadyScheduling(ctx context.Context, name string, uid types.UID, owner string, originallySchedulable bool) error {
	return n.restoreScheduling(ctx, name, uid, owner, originallySchedulable, true)
}

func (n *NodeMigrationManager) restoreScheduling(ctx context.Context, name string, uid types.UID, owner string, originallySchedulable, requireReady bool) error {
	if owner == "" {
		return fmt.Errorf("restoring Node scheduling: execution ownership is required")
	}
	node, err := n.node(ctx, name, uid)
	if err != nil {
		return err
	}
	if requireReady {
		ready := false
		for _, c := range node.Status.Conditions {
			if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue {
				ready = true
			}
		}
		if !ready {
			return fmt.Errorf("restoring Node %q scheduling: Node is not Ready", name)
		}
	}
	if !originallySchedulable || node.Annotations[nodeCordonOwnerAnnotation] != owner {
		return nil
	}
	delete(node.Annotations, nodeCordonOwnerAnnotation)
	node.Spec.Unschedulable = false
	if err := execution.Check(ctx); err != nil {
		return err
	}
	if _, err := n.client.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("restoring Node %q scheduling: %w", name, err)
	}
	return nil
}

// Drain performs one nonblocking eviction pass. false means eviction or pod
// termination is pending. Unmanaged pods block instead of forcing deletion;
// controller-managed pods with emptyDir volumes are evicted normally via
// policy/v1 Eviction (matching OpenShift MCO/MAO node drain behavior). Mirror,
// DaemonSet, and OpenShift control-plane static-pod guard pods remain on the
// Node.
func (n *NodeMigrationManager) Drain(ctx context.Context, name string, uid types.UID) (bool, error) {
	node, err := n.node(ctx, name, uid)
	if err != nil {
		return false, err
	}
	if !node.Spec.Unschedulable {
		return false, fmt.Errorf("draining Node %q: Node is not cordoned", name)
	}
	pods, err := n.client.CoreV1().Pods("").List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + name})
	if err != nil {
		return false, fmt.Errorf("listing Node %q pods: %w", name, err)
	}
	pending := false
	for i := range pods.Items {
		pod := &pods.Items[i]
		// Fake clients and unexpected API responses must not widen drain scope.
		if pod.Spec.NodeName != name {
			continue
		}
		skip, err := migrationDrainDisposition(pod)
		if err != nil {
			return false, err
		}
		if skip {
			continue
		}
		pending = true
		if pod.DeletionTimestamp != nil {
			continue
		}
		current, err := n.node(ctx, name, uid)
		if err != nil {
			return false, err
		}
		if !current.Spec.Unschedulable {
			return false, fmt.Errorf("draining Node %q: cordon was removed", name)
		}
		if err := execution.Check(ctx); err != nil {
			return false, err
		}
		podUID := pod.UID
		if podUID == "" {
			return false, fmt.Errorf("evicting pod %s/%s: pod UID is missing", pod.Namespace, pod.Name)
		}
		err = n.client.CoreV1().Pods(pod.Namespace).EvictV1(ctx, &policyv1.Eviction{
			ObjectMeta:    metav1.ObjectMeta{Namespace: pod.Namespace, Name: pod.Name},
			DeleteOptions: &metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &podUID}},
		})
		if apierrors.IsTooManyRequests(err) || apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("evicting pod %s/%s: %w", pod.Namespace, pod.Name, err)
		}
	}
	if pending {
		return false, nil
	}
	current, err := n.node(ctx, name, uid)
	if err != nil {
		return false, err
	}
	if !current.Spec.Unschedulable {
		return false, fmt.Errorf("draining Node %q: cordon was removed", name)
	}
	if err := execution.Check(ctx); err != nil {
		return false, err
	}
	return true, nil
}

func migrationDrainDisposition(pod *corev1.Pod) (bool, error) {
	if pod.Annotations[corev1.MirrorPodAnnotationKey] != "" {
		return true, nil
	}
	owner := metav1.GetControllerOf(pod)
	if owner != nil && owner.Kind == "DaemonSet" {
		return true, nil
	}
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return true, nil
	}
	if isOpenShiftControlPlaneGuardPod(pod) {
		return true, nil
	}
	if owner == nil {
		return false, fmt.Errorf("draining pod %s/%s: unmanaged pod requires administrator handling", pod.Namespace, pod.Name)
	}
	return false, nil
}

// isOpenShiftControlPlaneGuardPod identifies the bare guard pods managed by
// OpenShift static-pod operators. Evicting them triggers immediate operator
// recreation with spec.nodeName pinned, which would loop Drain indefinitely.
func isOpenShiftControlPlaneGuardPod(pod *corev1.Pod) bool {
	if pod.Labels["app"] != "guard" || pod.Spec.ServiceAccountName != "guard-sa" {
		return false
	}
	if pod.Spec.NodeName == "" || !strings.HasSuffix(pod.Name, "-"+pod.Spec.NodeName) {
		return false
	}
	switch pod.Namespace {
	case "openshift-etcd",
		"openshift-kube-apiserver",
		"openshift-kube-controller-manager",
		"openshift-kube-scheduler":
		return true
	default:
		return false
	}
}
