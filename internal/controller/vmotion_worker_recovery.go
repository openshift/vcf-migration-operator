package controller

import (
	"fmt"
	"strings"

	vimtypes "github.com/vmware/govmomi/vim25/types"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/vsphere"
)

// validateHotWorkerPlacement requires every observed datastore/network reference
// to match the frozen destination. Extra ISO datastores or secondary networks
// fail closed rather than being ignored during release qualification.
func validateHotWorkerPlacement(frozen *migrationv1alpha1.NodeMigrationProgress, destination string, observed vsphere.VMotionVM) error {
	return validateVMotionDestinationPlacement(frozen, destination, observed, string(vimtypes.VirtualMachinePowerStatePoweredOn))
}

func validateVMotionDestinationPlacement(frozen *migrationv1alpha1.NodeMigrationProgress, destination string, observed vsphere.VMotionVM, wantPowerState string) error {
	if frozen == nil || !strings.EqualFold(observed.BIOSUUID, frozen.VMBIOSUUID) || observed.PowerState != wantPowerState || observed.InventoryPath == "" || observed.Host == "" {
		return fmt.Errorf("verifying VMotion destination: VM identity, power or inventory evidence is unavailable")
	}
	if frozen.TargetDatacenter == "" || frozen.TargetResourcePool == "" || observed.ResourcePoolPath != frozen.TargetResourcePool ||
		!allHotWorkerPathsMatch(observed.DatastorePaths, frozen.TargetDatastore) || !allHotWorkerPathsMatch(observed.NetworkPaths, effectiveVMotionNetwork(frozen.TargetDatacenter, frozen.TargetNetwork)) {
		return fmt.Errorf("verifying VMotion destination: pool, datastore or network differs from frozen placement")
	}
	pool, owner := observed.ResourcePoolRef, observed.ResourcePoolOwner
	if pool.VCenter != destination || pool.Datacenter != frozen.TargetDatacenter || pool.Type != "ResourcePool" || pool.Value == "" ||
		owner.VCenter != destination || owner.Datacenter != frozen.TargetDatacenter || owner.Value == "" ||
		(owner.Type != "ClusterComputeResource" && owner.Type != "ComputeResource") || observed.HostComputeResourceRef != owner {
		return fmt.Errorf("verifying VMotion destination: host or resource-pool ownership is outside frozen scope")
	}
	return nil
}

func allHotWorkerPathsMatch(paths []string, expected string) bool {
	if expected == "" || len(paths) == 0 {
		return false
	}
	for _, path := range paths {
		if path != expected {
			return false
		}
	}
	return true
}

func validateHotNodeLease(frozen *migrationv1alpha1.NodeMigrationProgress, expectedRole string, node *corev1.Node, lease *coordinationv1.Lease) error {
	if frozen == nil || node == nil || node.Name != frozen.Name || node.UID != frozen.NodeUID || node.Spec.ProviderID != frozen.ProviderID || node.DeletionTimestamp != nil {
		return fmt.Errorf("verifying Hot worker recovery: Node identity changed or is unavailable")
	}
	role, err := vmotionNodeRole(node)
	if err != nil || role != expectedRole {
		return fmt.Errorf("verifying Hot worker recovery: frozen %s role is not preserved", expectedRole)
	}
	if lease == nil || lease.Namespace != "kube-node-lease" || lease.Name != node.Name || lease.UID == "" || lease.DeletionTimestamp != nil ||
		lease.Spec.RenewTime == nil || lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != node.Name {
		return fmt.Errorf("verifying Hot worker recovery: Node Lease evidence is unavailable or mismatched")
	}
	for _, owner := range lease.OwnerReferences {
		if owner.APIVersion == "v1" && owner.Kind == "Node" && owner.UID == node.UID && owner.Name == node.Name {
			return nil
		}
	}
	return fmt.Errorf("verifying Hot worker recovery: Lease ownership does not bind to frozen Node")
}

// hotWorkerRecovered accepts only a strictly newer renewal from the same Lease
// captured after destination verification, plus current Node identity and Ready.
func hotWorkerRecovered(frozen *migrationv1alpha1.NodeMigrationProgress, node *corev1.Node, lease *coordinationv1.Lease) (bool, error) {
	return hotNodeRecovered(frozen, vmotionWorkerRole, node, lease)
}

func hotNodeRecovered(frozen *migrationv1alpha1.NodeMigrationProgress, expectedRole string, node *corev1.Node, lease *coordinationv1.Lease) (bool, error) {
	if err := validateHotNodeLease(frozen, expectedRole, node, lease); err != nil {
		return false, err
	}
	if frozen.RecoveryLeaseUID == "" || frozen.RecoveryLeaseRenewTime == nil || frozen.RecoveryStartedAt == nil {
		return false, fmt.Errorf("verifying Hot worker recovery: post-relocation baseline is missing")
	}
	if lease.UID != frozen.RecoveryLeaseUID {
		return false, fmt.Errorf("verifying Hot worker recovery: Lease was replaced")
	}
	if !lease.Spec.RenewTime.After(frozen.RecoveryLeaseRenewTime.Time) || !lease.Spec.RenewTime.After(frozen.RecoveryStartedAt.Time) {
		return false, nil
	}
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue {
			return true, nil
		}
	}
	return false, nil
}
