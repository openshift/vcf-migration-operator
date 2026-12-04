package openshift

import (
	"context"
	"fmt"
	"reflect"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// CheckOperatorAvailability is the read-only admission gate for a future node
// disruption. Call it again immediately before drain; this is not an eviction
// reservation and never bypasses the eviction API or its PDB checks.
func (p *PodManager) CheckOperatorAvailability(ctx context.Context, namespace, deploymentName, plannedNode string) (bool, error) {
	if namespace == "" || deploymentName == "" || plannedNode == "" {
		return false, fmt.Errorf("checking operator availability: namespace, deployment and planned node are required")
	}
	deployment, err := p.client.AppsV1().Deployments(namespace).Get(ctx, deploymentName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("getting operator deployment: %w", err)
	}
	if deployment.DeletionTimestamp != nil || deployment.Spec.Replicas == nil || *deployment.Spec.Replicas < 2 {
		return false, nil
	}
	selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
	if err != nil || selector.Empty() {
		return false, fmt.Errorf("checking operator availability: invalid deployment selector")
	}
	pdb, err := p.client.PolicyV1().PodDisruptionBudgets(namespace).Get(ctx, deploymentName+"-availability", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("getting operator disruption budget: %w", err)
	}
	if pdb.DeletionTimestamp != nil || pdb.Spec.MinAvailable == nil || pdb.Spec.MinAvailable.Type != intstr.Int || pdb.Spec.MinAvailable.IntVal != 1 ||
		pdb.Status.ObservedGeneration != pdb.Generation || pdb.Status.DisruptionsAllowed < 1 {
		return false, nil
	}
	if !reflect.DeepEqual(pdb.Spec.Selector, deployment.Spec.Selector) {
		return false, nil
	}
	budgetSelector, err := metav1.LabelSelectorAsSelector(pdb.Spec.Selector)
	if err != nil || budgetSelector.Empty() {
		return false, fmt.Errorf("checking operator availability: invalid disruption budget selector")
	}
	pods, err := p.client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		return false, fmt.Errorf("listing operator replicas: %w", err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !isReadyOffNodeOperatorReplica(pod, plannedNode) || !budgetSelector.Matches(labels.Set(pod.Labels)) {
			continue
		}
		available, err := p.isHealthyOperatorReplica(ctx, pod, deployment.UID)
		if err != nil || available {
			return available, err
		}
	}
	return false, nil
}

func isReadyOffNodeOperatorReplica(pod *corev1.Pod, plannedNode string) bool {
	return pod.Spec.NodeName != "" && pod.Spec.NodeName != plannedNode && pod.DeletionTimestamp == nil &&
		pod.Status.Phase == corev1.PodRunning && isPodReady(pod)
}

func (p *PodManager) isHealthyOperatorReplica(ctx context.Context, pod *corev1.Pod, deploymentUID types.UID) (bool, error) {
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.Kind != "ReplicaSet" {
		return false, nil
	}
	rs, err := p.client.AppsV1().ReplicaSets(pod.Namespace).Get(ctx, owner.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("getting operator replica ownership: %w", err)
	}
	rsOwner := metav1.GetControllerOf(rs)
	if rs.UID != owner.UID || rsOwner == nil || rsOwner.Kind != "Deployment" || rsOwner.UID != deploymentUID || rs.DeletionTimestamp != nil {
		return false, nil
	}
	node, err := p.client.CoreV1().Nodes().Get(ctx, pod.Spec.NodeName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("getting standby operator node: %w", err)
	}
	if node.DeletionTimestamp != nil {
		return false, nil
	}
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue {
			return true, nil
		}
	}
	return false, nil
}
