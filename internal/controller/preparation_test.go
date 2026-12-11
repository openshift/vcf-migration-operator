package controller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
)

func TestConsumerReloadNeverDeletesReplacement(t *testing.T) {
	r, kube, _, _ := msEnv(t)
	ctx := context.Background()
	original := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ccoNamespace, Name: "ccm", UID: "original",
		Labels: map[string]string{"k8s-app": "vsphere-cloud-controller-manager"}}}
	if _, err := kube.CoreV1().Pods(ccoNamespace).Create(ctx, original, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	deletes := 0
	kube.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		deletes++
		options := action.(k8stesting.DeleteAction).GetDeleteOptions()
		if options.Preconditions == nil || options.Preconditions.UID == nil || *options.Preconditions.UID != original.UID {
			t.Error("consumer deletion must include original UID precondition")
		}
		return false, nil, nil
	})
	checkpoint := preparationCheckpoint{Pods: []preparationPod{{Namespace: ccoNamespace, Name: "ccm", UID: "original"}}}
	if ready, err := r.reloadCheckpointConsumers(ctx, checkpoint); err != nil || ready {
		t.Fatalf("first reload: ready %t, error %v", ready, err)
	}
	replacement := original.DeepCopy()
	replacement.UID = "replacement"
	if _, err := kube.CoreV1().Pods(ccoNamespace).Create(ctx, replacement, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if ready, err := r.reloadCheckpointConsumers(ctx, checkpoint); err != nil || !ready {
			t.Fatalf("retry reload: ready %t, error %v", ready, err)
		}
	}
	if deletes != 1 {
		t.Fatalf("reload deleted %d pods, want original only", deletes)
	}
}

func TestConsumerReloadCheckpointPersistsBeforeDeletion(t *testing.T) {
	r, kube, _, migration := msEnv(t)
	ctx := context.Background()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ccoNamespace, Name: "ccm", UID: "original",
		Labels: map[string]string{"k8s-app": "vsphere-cloud-controller-manager"}}}
	if _, err := kube.CoreV1().Pods(ccoNamespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	checkpoint, err := r.checkpointConsumerReload(ctx, migration)
	if err != nil {
		t.Fatal(err)
	}
	if checkpoint.Revision == "" || len(checkpoint.Pods) != 2 {
		t.Fatalf("unexpected checkpoint %+v", checkpoint)
	}
	if _, err := kube.CoreV1().Pods(ccoNamespace).Get(ctx, pod.Name, metav1.GetOptions{}); err != nil {
		t.Fatalf("checkpoint deleted pod: %v", err)
	}
	stored, err := readPreparationCheckpoint(migration)
	if err != nil || stored.Revision != checkpoint.Revision {
		t.Fatalf("read checkpoint: %+v, %v", stored, err)
	}
}

func TestConsumerCheckpointRejectsUnrelatedPod(t *testing.T) {
	r, kube, _, _ := msEnv(t)
	ctx := context.Background()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "unrelated", Name: "application", UID: "application"}}
	if _, err := kube.CoreV1().Pods(pod.Namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	checkpoint := preparationCheckpoint{Pods: []preparationPod{{Namespace: pod.Namespace, Name: pod.Name, UID: pod.UID}}}
	if _, err := r.reloadCheckpointConsumers(ctx, checkpoint); err == nil {
		t.Fatal("checkpoint authorized unrelated pod deletion")
	}
}
