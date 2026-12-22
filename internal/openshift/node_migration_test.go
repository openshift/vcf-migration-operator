package openshift

import (
	"context"
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openshift/vcf-migration-operator/internal/execution"
)

func TestNodeMigrationPreservesOriginalCordon(t *testing.T) {
	ctx := context.Background()
	kube := fake.NewClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "original"}, Spec: corev1.NodeSpec{Unschedulable: true}})
	manager := NewNodeMigrationManager(kube)
	if err := manager.Cordon(ctx, "worker", "original", "execution"); err != nil {
		t.Fatal(err)
	}
	if err := manager.RestoreScheduling(ctx, "worker", "original", "execution", true); err != nil {
		t.Fatal(err)
	}
	node, err := kube.CoreV1().Nodes().Get(ctx, "worker", metav1.GetOptions{})
	if err != nil || !node.Spec.Unschedulable || node.Annotations[nodeCordonOwnerAnnotation] != "" {
		t.Fatalf("original cordon changed: %+v, %v", node, err)
	}
}

func TestNodeMigrationCordonOwnershipAndPause(t *testing.T) {
	ctx := context.Background()
	kube := fake.NewClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "original"}})
	manager := NewNodeMigrationManager(kube)
	if err := manager.Cordon(ctx, "worker", "replacement", "execution"); err == nil {
		t.Fatal("replacement Node was accepted")
	}
	paused := execution.WithCheck(ctx, func(context.Context) error { return fmt.Errorf("paused") })
	if err := manager.Cordon(paused, "worker", "original", "execution"); err == nil {
		t.Fatal("paused cordon was accepted")
	}
	if err := manager.Cordon(ctx, "worker", "original", "execution"); err != nil {
		t.Fatal(err)
	}
	if err := manager.RestoreScheduling(ctx, "worker", "original", "other", true); err != nil {
		t.Fatal(err)
	}
	node, err := kube.CoreV1().Nodes().Get(ctx, "worker", metav1.GetOptions{})
	if err != nil || !node.Spec.Unschedulable {
		t.Fatal("another execution restored scheduling")
	}
	if err := manager.RestoreScheduling(ctx, "worker", "original", "execution", true); err != nil {
		t.Fatal(err)
	}
	node, err = kube.CoreV1().Nodes().Get(ctx, "worker", metav1.GetOptions{})
	if err != nil || node.Spec.Unschedulable {
		t.Fatalf("owned cordon not restored: %v", err)
	}
}

func TestNodeMigrationDrainPDBRefusal(t *testing.T) {
	controller := true
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "workload", Name: "pod", UID: "pod-uid",
		OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "workload", Controller: &controller}}}, Spec: corev1.PodSpec{NodeName: "worker"}}
	kube := fake.NewClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "original"}, Spec: corev1.NodeSpec{Unschedulable: true}}, pod)
	evictions, deletes := 0, 0
	kube.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "eviction" {
			return false, nil, nil
		}
		evictions++
		return true, nil, apierrors.NewTooManyRequests("PDB refuses eviction", 1)
	})
	kube.PrependReactor("delete", "pods", func(k8stesting.Action) (bool, runtime.Object, error) { deletes++; return false, nil, nil })
	ready, err := NewNodeMigrationManager(kube).Drain(context.Background(), "worker", "original")
	if err != nil || ready || evictions != 1 || deletes != 0 {
		t.Fatalf("Drain: ready %t, error %v, evictions %d, deletes %d", ready, err, evictions, deletes)
	}
}

func TestNodeMigrationDrainSafety(t *testing.T) {
	controller := true
	for _, tt := range []struct {
		name          string
		pod           corev1.Pod
		skip, blocked bool
	}{
		{name: "mirror", pod: corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{corev1.MirrorPodAnnotationKey: "hash"}}}, skip: true},
		{name: "daemon", pod: corev1.Pod{ObjectMeta: metav1.ObjectMeta{OwnerReferences: []metav1.OwnerReference{{Kind: "DaemonSet", Controller: &controller}}}}, skip: true},
		{name: "unmanaged", blocked: true},
		{name: "emptyDir", pod: corev1.Pod{ObjectMeta: metav1.ObjectMeta{OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Controller: &controller}}},
			Spec: corev1.PodSpec{Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}}}, skip: false, blocked: false},
		{name: "openshiftControlPlaneGuard", pod: corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "openshift-etcd", Name: "etcd-guard-control-plane-0", Labels: map[string]string{"app": "guard"}},
			Spec:       corev1.PodSpec{NodeName: "control-plane-0", ServiceAccountName: "guard-sa"},
		}, skip: true},
		{name: "openshiftApiserverGuard", pod: corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "openshift-kube-apiserver", Name: "kube-apiserver-guard-control-plane-0", Labels: map[string]string{"app": "guard"}},
			Spec:       corev1.PodSpec{NodeName: "control-plane-0", ServiceAccountName: "guard-sa"},
		}, skip: true},
		{name: "nonCoreGuardLabelBlocked", pod: corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "user-ns", Name: "app-guard-control-plane-0", Labels: map[string]string{"app": "guard"}},
			Spec:       corev1.PodSpec{NodeName: "control-plane-0", ServiceAccountName: "guard-sa"},
		}, blocked: true},
		{name: "wrongServiceAccountGuardBlocked", pod: corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "openshift-etcd", Name: "etcd-guard-control-plane-0", Labels: map[string]string{"app": "guard"}},
			Spec:       corev1.PodSpec{NodeName: "control-plane-0", ServiceAccountName: "default"},
		}, blocked: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			skip, err := migrationDrainDisposition(&tt.pod)
			if skip != tt.skip || (err != nil) != tt.blocked {
				t.Fatalf("disposition: skip %t, error %v", skip, err)
			}
		})
	}
}
