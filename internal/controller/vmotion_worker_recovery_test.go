package controller

import (
	"testing"
	"time"

	vimtypes "github.com/vmware/govmomi/vim25/types"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/vsphere"
)

func TestHotWorkerRecoveryRequiresFreshBoundLease(t *testing.T) {
	for _, tt := range []struct {
		name           string
		mutate         func(*corev1.Node, *coordinationv1.Lease)
		ready, blocked bool
	}{
		{name: "unchanged Ready and Lease"},
		{name: "fresh renewal", mutate: func(_ *corev1.Node, l *coordinationv1.Lease) {
			l.Spec.RenewTime.Time = l.Spec.RenewTime.Add(time.Second)
		}, ready: true},
		{name: "replaced Lease", mutate: func(_ *corev1.Node, l *coordinationv1.Lease) { l.UID = "replaced-lease-uid" }, blocked: true},
		{name: "replaced Node", mutate: func(n *corev1.Node, _ *coordinationv1.Lease) { n.UID = "replaced-node-uid" }, blocked: true},
		{name: "provider drift", mutate: func(n *corev1.Node, _ *coordinationv1.Lease) { n.Spec.ProviderID = "unexpected-provider" }, blocked: true},
		{name: "Lease ownership missing", mutate: func(_ *corev1.Node, l *coordinationv1.Lease) { l.OwnerReferences = nil }, blocked: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			now := metav1.NewMicroTime(time.Now())
			baseline := metav1.NewMicroTime(now.Time)
			frozen := &migrationv1alpha1.NodeMigrationProgress{Name: "worker", NodeUID: "node", ProviderID: "provider",
				RecoveryLeaseUID: "lease", RecoveryLeaseRenewTime: &baseline, RecoveryStartedAt: &now}
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "node", Labels: map[string]string{"node-role.kubernetes.io/worker": ""}},
				Spec: corev1.NodeSpec{ProviderID: "provider"}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
			holder := "worker"
			lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-node-lease", Name: "worker", UID: "lease",
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Node", Name: "worker", UID: "node"}}},
				Spec: coordinationv1.LeaseSpec{HolderIdentity: &holder, RenewTime: baseline.DeepCopy()}}
			if tt.mutate != nil {
				tt.mutate(node, lease)
			}
			ready, err := hotWorkerRecovered(frozen, node, lease)
			if ready != tt.ready || (err != nil) != tt.blocked {
				t.Fatalf("hotWorkerRecovered: ready %t, error %v", ready, err)
			}
		})
	}
}

func TestHotWorkerDestinationRequiresFullPlacement(t *testing.T) {
	frozen := &migrationv1alpha1.NodeMigrationProgress{VMBIOSUUID: "uuid", TargetDatacenter: "dc", TargetResourcePool: "/dc/host/cluster/Resources", TargetDatastore: "/dc/datastore/ds", TargetNetwork: "/dc/network/net"}
	pool := vsphere.VMotionManagedObjectReference{VCenter: "destination", Datacenter: "dc", Type: "ResourcePool", Value: "pool"}
	owner := vsphere.VMotionManagedObjectReference{VCenter: "destination", Datacenter: "dc", Type: "ClusterComputeResource", Value: "cluster"}
	for _, tt := range []struct {
		name    string
		mutate  func(*vsphere.VMotionVM)
		blocked bool
	}{
		{name: "full placement"},
		{name: "missing networks", mutate: func(v *vsphere.VMotionVM) { v.NetworkPaths = nil }, blocked: true},
		{name: "wrong datastore", mutate: func(v *vsphere.VMotionVM) { v.DatastorePaths = []string{"unexpected-datastore"} }, blocked: true},
		{name: "wrong host cluster", mutate: func(v *vsphere.VMotionVM) { v.HostComputeResourceRef.Value = "unexpected-host-owner" }, blocked: true},
		{name: "powered off", mutate: func(v *vsphere.VMotionVM) { v.PowerState = string(vimtypes.VirtualMachinePowerStatePoweredOff) }, blocked: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			observed := vsphere.VMotionVM{BIOSUUID: "uuid", PowerState: string(vimtypes.VirtualMachinePowerStatePoweredOn), InventoryPath: "/dc/vm/worker", Host: "/dc/host/cluster/host",
				ResourcePoolPath: frozen.TargetResourcePool, ResourcePoolRef: pool, ResourcePoolOwner: owner, HostComputeResourceRef: owner,
				DatastorePaths: []string{frozen.TargetDatastore}, NetworkPaths: []string{frozen.TargetNetwork}}
			if tt.mutate != nil {
				tt.mutate(&observed)
			}
			if err := validateHotWorkerPlacement(frozen, "destination", observed); (err != nil) != tt.blocked {
				t.Fatalf("validateHotWorkerPlacement: %v", err)
			}
		})
	}
}
