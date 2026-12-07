package openshift

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakekube "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestCordonRejectsForeignOwnerEvenWhenUnschedulable(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "node", Annotations: map[string]string{nodeCordonOwnerAnnotation: "previous-execution"}}, Spec: corev1.NodeSpec{Unschedulable: true}}
	kube := fakekube.NewSimpleClientset(node)
	if err := NewNodeMigrationManager(kube).Cordon(context.Background(), node.Name, node.UID, "new-execution"); err == nil {
		t.Fatal("Cordon: accepted another execution's cordon")
	}
}

func TestDrainRechecksCordonAfterPodList(t *testing.T) {
	for _, withPod := range []bool{false, true} {
		name := "empty"
		if withPod {
			name = "pod-present"
		}
		t.Run(name, func(t *testing.T) {
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "node"}, Spec: corev1.NodeSpec{Unschedulable: true}}
			kube := fakekube.NewSimpleClientset(node)
			if withPod {
				controller := true
				pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "workload", Name: "pod", UID: "pod", OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Controller: &controller}}}, Spec: corev1.PodSpec{NodeName: node.Name}}
				if _, err := kube.CoreV1().Pods(pod.Namespace).Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			kube.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				uncordoned := node.DeepCopy()
				uncordoned.Spec.Unschedulable = false
				if err := kube.Tracker().Update(schema.GroupVersionResource{Version: "v1", Resource: "nodes"}, uncordoned, ""); err != nil {
					return true, nil, err
				}
				return false, nil, nil
			})
			ready, err := NewNodeMigrationManager(kube).Drain(context.Background(), node.Name, node.UID)
			if err == nil || ready {
				t.Fatalf("Drain: accepted removed cordon, ready=%t error=%v", ready, err)
			}
			for _, action := range kube.Actions() {
				if action.GetSubresource() == "eviction" {
					t.Fatal("Drain: evicted after cordon removal")
				}
			}
		})
	}
}

func TestRecoveryRestoreRequiresCurrentReady(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "node", Annotations: map[string]string{nodeCordonOwnerAnnotation: "execution"}}, Spec: corev1.NodeSpec{Unschedulable: true}}
	kube := fakekube.NewSimpleClientset(node)
	if err := NewNodeMigrationManager(kube).RestoreReadyScheduling(context.Background(), node.Name, node.UID, "execution", true); err == nil {
		t.Fatal("RestoreReadyScheduling: restored non-Ready Node")
	}
	got, err := kube.CoreV1().Nodes().Get(context.Background(), node.Name, metav1.GetOptions{})
	if err != nil || !got.Spec.Unschedulable {
		t.Fatalf("RestoreReadyScheduling: removed cordon, error=%v", err)
	}
}
