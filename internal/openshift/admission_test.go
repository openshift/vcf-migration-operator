package openshift

import (
	"context"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	fakekube "k8s.io/client-go/kubernetes/fake"
)

func TestValidateTargetFailureDomains(t *testing.T) {
	wanted := configv1.VSpherePlatformFailureDomainSpec{Name: "destination-fd", Server: "destination-vc", Region: "region", Zone: "zone",
		Topology: configv1.VSpherePlatformTopology{Datacenter: "dc", ComputeCluster: "/dc/host/cluster", Datastore: "/dc/datastore/ds", Networks: []string{"/dc/network/net"}}}
	for _, tt := range []struct {
		name    string
		mutate  func(*configv1.VSpherePlatformFailureDomainSpec)
		blocked bool
	}{
		{name: "matching configuration"},
		{name: "server drift", mutate: func(fd *configv1.VSpherePlatformFailureDomainSpec) { fd.Server = "unexpected-vc" }, blocked: true},
		{name: "cluster drift", mutate: func(fd *configv1.VSpherePlatformFailureDomainSpec) { fd.Topology.ComputeCluster = "unexpected-cluster" }, blocked: true},
		{name: "network drift", mutate: func(fd *configv1.VSpherePlatformFailureDomainSpec) { fd.Topology.Networks = nil }, blocked: true},
		{name: "zone drift", mutate: func(fd *configv1.VSpherePlatformFailureDomainSpec) { fd.Zone = "unexpected-zone" }, blocked: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			existing := wanted.DeepCopy()
			if tt.mutate != nil {
				tt.mutate(existing)
			}
			err := ValidateTargetFailureDomains([]configv1.VSpherePlatformFailureDomainSpec{*existing}, []configv1.VSpherePlatformFailureDomainSpec{wanted})
			if (err != nil) != tt.blocked {
				t.Fatalf("ValidateTargetFailureDomains: %v", err)
			}
		})
	}
}

func TestRequiredConsumersAggregateAlternativeSelectors(t *testing.T) {
	for _, variant := range []string{"k8s-app", "infrastructure.openshift.io/cloud-controller-manager"} {
		for _, missing := range []string{"", ccmPodsNamespace, ccmOperatorNamespace, kcmPodsNamespace} {
			t.Run(variant+"/"+missing, func(t *testing.T) {
				var objects []runtime.Object
				for _, namespace := range []string{ccmPodsNamespace, ccmOperatorNamespace, kcmPodsNamespace} {
					if namespace == missing {
						continue
					}
					key, value := "name", "cluster-cloud-controller-manager-operator"
					if namespace == ccmPodsNamespace {
						key, value = variant, "vsphere-cloud-controller-manager"
						if variant != "k8s-app" {
							value = "CCM"
						}
					}
					if namespace == kcmPodsNamespace {
						key, value = "app", "kube-controller-manager"
					}
					objects = append(objects, newTestPod("consumer", namespace, map[string]string{key: value}, true))
				}
				status, err := NewPodManager(fakekube.NewSimpleClientset(objects...)).CheckVSpherePodsReady(context.Background())
				if err != nil || status.AllReady != (missing == "") {
					t.Fatalf("CheckVSpherePodsReady: %+v, %v", status, err)
				}
			})
		}
	}
}

func TestTerminatingReadyConsumerIsNotReady(t *testing.T) {
	now := metav1.Now()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now}, Status: corev1.PodStatus{
		Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
	if isPodReady(pod) {
		t.Fatal("isPodReady: terminating consumer must block readiness")
	}
}
