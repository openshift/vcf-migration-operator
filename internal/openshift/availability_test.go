package openshift

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
)

func TestOperatorAvailabilityAdmission(t *testing.T) {
	for _, tt := range []struct {
		name      string
		onPlanned bool
		mutate    func(*corev1.Pod, *corev1.Node, *policyv1.PodDisruptionBudget)
		want      bool
	}{
		{name: "ready standby", onPlanned: true, want: true},
		{name: "same node", mutate: func(p *corev1.Pod, _ *corev1.Node, _ *policyv1.PodDisruptionBudget) { p.Spec.NodeName = "planned" }},
		{name: "terminating pod", mutate: func(p *corev1.Pod, _ *corev1.Node, _ *policyv1.PodDisruptionBudget) {
			now := metav1.Now()
			p.DeletionTimestamp = &now
		}},
		{name: "unready node", mutate: func(_ *corev1.Pod, n *corev1.Node, _ *policyv1.PodDisruptionBudget) { n.Status.Conditions = nil }},
		{name: "PDB refuses with pod on planned node", onPlanned: true, mutate: func(_ *corev1.Pod, _ *corev1.Node, p *policyv1.PodDisruptionBudget) { p.Status.DisruptionsAllowed = 0 }},
		{name: "PDB zero allowed after planned node evicted", mutate: func(_ *corev1.Pod, _ *corev1.Node, p *policyv1.PodDisruptionBudget) { p.Status.DisruptionsAllowed = 0 }, want: true},
		{name: "stale PDB", mutate: func(_ *corev1.Pod, _ *corev1.Node, p *policyv1.PodDisruptionBudget) { p.Status.ObservedGeneration = 0 }},
		{name: "unowned pod", mutate: func(p *corev1.Pod, _ *corev1.Node, _ *policyv1.PodDisruptionBudget) { p.OwnerReferences = nil }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			controller, replicas := true, int32(2)
			selector := &metav1.LabelSelector{MatchLabels: map[string]string{"app": "operator"}}
			deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "operator", Name: "manager", UID: "deployment"},
				Spec: appsv1.DeploymentSpec{Replicas: &replicas, Selector: selector}}
			rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Namespace: "operator", Name: "manager-rs", UID: "rs",
				OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: "manager", UID: deployment.UID, Controller: &controller}}}}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "operator", Name: "standby", Labels: selector.MatchLabels,
				OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: &controller}}},
				Spec: corev1.PodSpec{NodeName: "other"}, Status: corev1.PodStatus{Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "other"}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
			minimum := intstr.FromInt32(1)
			pdb := &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Namespace: "operator", Name: "manager-availability", Generation: 1},
				Spec:   policyv1.PodDisruptionBudgetSpec{MinAvailable: &minimum, Selector: selector},
				Status: policyv1.PodDisruptionBudgetStatus{ObservedGeneration: 1, DisruptionsAllowed: 1}}
			if tt.mutate != nil {
				tt.mutate(pod, node, pdb)
			}
			client := fake.NewClientset(deployment, rs, pod, node, pdb)
			if tt.onPlanned {
				plannedPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "operator", Name: "active", Labels: selector.MatchLabels,
					OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: &controller}}},
					Spec: corev1.PodSpec{NodeName: "planned"}, Status: corev1.PodStatus{Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
				if _, err := client.CoreV1().Pods("operator").Create(context.Background(), plannedPod, metav1.CreateOptions{}); err != nil {
					t.Fatalf("creating planned pod: %v", err)
				}
			}
			manager := NewPodManager(client)
			got, err := manager.CheckOperatorAvailability(context.Background(), "operator", "manager", "planned")
			if err != nil || got != tt.want {
				t.Fatalf("CheckOperatorAvailability: got %t, error %v, want %t", got, err, tt.want)
			}
		})
	}
}
