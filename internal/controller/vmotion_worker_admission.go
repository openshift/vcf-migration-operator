package controller

import (
	"context"
	"fmt"
	"strings"

	vimtypes "github.com/vmware/govmomi/vim25/types"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/execution"
	"github.com/openshift/vcf-migration-operator/internal/openshift"
	"github.com/openshift/vcf-migration-operator/internal/vsphere"
)

func (r *VmwareCloudFoundationMigrationReconciler) admitHotWorker(ctx context.Context, m *migrationv1alpha1.VmwareCloudFoundationMigration, n *migrationv1alpha1.NodeMigrationProgress, backend vsphere.VMotionReadOnlyBackend, namespace, deployment string) error {
	ctx, cancel := context.WithTimeout(ctx, vmotionReadTimeout)
	defer cancel()
	if err := execution.Check(ctx); err != nil {
		return err
	}
	if r.MachineClient == nil || r.MachineConfigClient == nil || r.DynamicClient == nil || r.StorageController == nil || namespace == "" || deployment == "" {
		return fmt.Errorf("admitting Hot worker: required admission clients or operator identity are missing")
	}
	if err := r.validateHotWorkerIdentities(ctx, m); err != nil {
		return err
	}
	if err := r.validateHotWorkerPreparation(ctx, m); err != nil {
		return err
	}
	if err := r.checkHotWorkerCluster(ctx, m); err != nil {
		return err
	}
	return r.checkHotWorkerPlacement(ctx, m, n, backend, namespace, deployment)
}

func (r *VmwareCloudFoundationMigrationReconciler) checkHotWorkerCluster(ctx context.Context, m *migrationv1alpha1.VmwareCloudFoundationMigration) error {
	support, err := openshift.GetVSphereMultiVCenterSupport(ctx, r.ConfigClient)
	if err != nil {
		return err
	}
	if !support.FeatureGateEnabled || support.UpgradeInProgress {
		return fmt.Errorf("admitting Hot worker: multi-vCenter feature unavailable or upgrade in progress")
	}
	manager := openshift.NewOperatorManager(r.ConfigClient)
	for _, name := range []string{"etcd", "kube-apiserver", "kube-controller-manager", "machine-config"} {
		healthy, msg, err := manager.IsOperatorHealthy(ctx, name)
		if err != nil {
			return err
		}
		if !healthy {
			return newTransientError(fmt.Errorf("admitting Hot worker: required operator %s is unhealthy (%s)", name, msg))
		}
	}
	stable, summary, err := manager.CheckAllOperatorsStable(ctx)
	if err != nil {
		return err
	}
	if !stable {
		return newTransientError(fmt.Errorf("admitting Hot worker: cluster operators are not stable (%s)", formatOperatorStabilityBlockers(summary)))
	}
	for _, name := range []string{"master", "worker"} {
		if _, err := r.MachineConfigClient.MachineconfigurationV1().MachineConfigPools().Get(ctx, name, metav1.GetOptions{}); err != nil {
			return fmt.Errorf("checking required MachineConfigPool %s: %w", name, err)
		}
	}
	converged, poolSummary, err := openshift.NewMachineConfigPoolManager(r.MachineConfigClient).CheckPoolsConverged(ctx)
	if err != nil {
		return err
	}
	if !converged {
		return newTransientError(fmt.Errorf("admitting Hot worker: MachineConfigPools are not converged (%s)", formatPoolConvergenceBlockers(poolSummary)))
	}
	if err := checkInterferingRolloutResources(ctx, r.DynamicClient); err != nil {
		return err
	}
	if m.Spec.MigrateStorage {
		return fmt.Errorf("admitting Hot worker: storage migration integration is not supported in this stage")
	}
	if err := checkNoVSphereCSIPersistentVolumes(ctx, r.KubeClient); err != nil {
		return err
	}
	if _, err := r.StorageController.CheckStorageManagement(ctx, false); err != nil {
		return err
	}
	return nil
}

func (r *VmwareCloudFoundationMigrationReconciler) checkHotWorkerPlacement(ctx context.Context, m *migrationv1alpha1.VmwareCloudFoundationMigration, n *migrationv1alpha1.NodeMigrationProgress, backend vsphere.VMotionReadOnlyBackend, namespace, deployment string) error {
	available, err := openshift.NewPodManager(r.KubeClient).CheckOperatorAvailability(ctx, namespace, deployment, n.Name)
	if err != nil {
		return err
	}
	if !available {
		return newTransientError(fmt.Errorf("admitting Hot worker: healthy off-node operator replica or disruption allowance is missing"))
	}
	s := m.Status.NodeMigration
	source, err := backend.InspectVM(ctx, s.FrozenPlan.SourceVCenter, s.FrozenPlan.SourceDatacenter, n.VMBIOSUUID)
	if err != nil {
		return err
	}
	if !strings.EqualFold(source.BIOSUUID, n.VMBIOSUUID) || source.InventoryPath != n.SourceInventoryPath || source.PowerState != string(vimtypes.VirtualMachinePowerStatePoweredOn) {
		return fmt.Errorf("admitting VMotion node: source VM identity, location or power changed")
	}
	if err := r.validateHotWorkerSourceOwner(ctx, m, n, source, backend); err != nil {
		return err
	}
	placement, err := r.targetVMotionPlacement(ctx, m, n)
	if err != nil {
		return err
	}
	if s.FrozenPlan.Mode == migrationv1alpha1.VMotionModeCold {
		if err := backend.CheckColdReadiness(ctx, s.FrozenPlan.SourceVCenter, s.FrozenPlan.SourceDatacenter, n.VMBIOSUUID, placement); err != nil {
			return err
		}
		return execution.Check(ctx)
	}
	checked, err := backend.CheckRelocate(ctx, s.FrozenPlan.SourceVCenter, s.FrozenPlan.SourceDatacenter, n.VMBIOSUUID, placement)
	if err != nil {
		return err
	}
	if err := evaluateVMotionCheckFindings(ctx, n.Name, checked.Findings); err != nil {
		return err
	}
	return execution.Check(ctx)
}

func evaluateVMotionCheckFindings(ctx context.Context, nodeName string, findings []vsphere.VMotionFinding) error {
	log := klog.FromContext(ctx)
	for _, f := range findings {
		if f.Severity == "Warning" {
			log.V(1).Info("native VMotion check reported nonfatal warning", "node", nodeName, "message", f.Message)
			continue
		}
		return fmt.Errorf("admitting VMotion for node %q: native feasibility returned %q finding: %s", nodeName, f.Severity, f.Message)
	}
	return nil
}

func (r *VmwareCloudFoundationMigrationReconciler) validateHotWorkerIdentities(ctx context.Context, m *migrationv1alpha1.VmwareCloudFoundationMigration) error {
	if r.MachineClient == nil {
		return fmt.Errorf("validating Hot worker identities: Machine API client is missing")
	}
	nodes, err := r.KubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	identities, err := collectVMotionNodeIdentities(nodes.Items)
	if err != nil {
		return err
	}
	s := m.Status.NodeMigration
	if s.Workers == nil || s.ControlPlane == nil || len(identities) != len(s.Workers.Nodes)+len(s.ControlPlane.Nodes) {
		return fmt.Errorf("admitting Hot worker: cluster Node membership changed")
	}
	for _, identity := range identities {
		frozen := vmotionActionNode(s, identity.node.Name)
		if frozen == nil || !strings.EqualFold(frozen.VMBIOSUUID, identity.biosUUID) || frozen.RequestedMode != s.FrozenPlan.Mode ||
			(frozen.OriginalSchedulingState != migrationv1alpha1.NodeMigrationSchedulingStateSchedulable && frozen.OriginalSchedulingState != migrationv1alpha1.NodeMigrationSchedulingStateUnschedulable) {
			return fmt.Errorf("admitting VMotion node: frozen BIOS UUID, mode or scheduling state is invalid")
		}
	}
	for i := range nodes.Items {
		node := &nodes.Items[i]
		frozen := vmotionActionNode(s, node.Name)
		if frozen == nil || frozen.NodeUID != node.UID || frozen.ProviderID != node.Spec.ProviderID || node.DeletionTimestamp != nil {
			return fmt.Errorf("admitting Hot worker: frozen Node identity changed")
		}
		role, err := vmotionNodeRole(node)
		if err != nil {
			return err
		}
		expectedRole := vmotionControlPlaneRole
		for _, worker := range s.Workers.Nodes {
			if worker.Name == node.Name {
				expectedRole = vmotionWorkerRole
			}
		}
		if role != expectedRole {
			return fmt.Errorf("admitting Hot worker: Node %q role changed", node.Name)
		}
		if !hotWorkerNodeReady(node) {
			return newTransientError(fmt.Errorf("admitting Hot worker: Node %q is not Ready", node.Name))
		}
		if err := validateFrozenHotWorkerDestination(m, frozen); err != nil {
			return err
		}
	}
	machines, err := r.MachineClient.MachineV1beta1().Machines(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	return validateVMotionMachineEligibility(identities, machines.Items)
}

func effectiveVMotionNetwork(datacenter, network string) string {
	if network == "" || datacenter == "" || strings.HasPrefix(network, "/") {
		return network
	}
	return "/" + strings.TrimPrefix(datacenter, "/") + "/network/" + network
}

func validateFrozenHotWorkerDestination(m *migrationv1alpha1.VmwareCloudFoundationMigration, frozen *migrationv1alpha1.NodeMigrationProgress) error {
	for _, fd := range m.Spec.FailureDomains {
		if fd.Name != frozen.TargetFailureDomain {
			continue
		}
		if !sameVMotionVCenter(fd.Server, m.Status.NodeMigration.FrozenPlan.DestinationVCenter) || fd.Topology.Datacenter != frozen.TargetDatacenter || openshift.EffectiveResourcePool(fd) != frozen.TargetResourcePool ||
			fd.Topology.Datastore != frozen.TargetDatastore || len(fd.Topology.Networks) != 1 || effectiveVMotionNetwork(fd.Topology.Datacenter, fd.Topology.Networks[0]) != effectiveVMotionNetwork(frozen.TargetDatacenter, frozen.TargetNetwork) {
			return fmt.Errorf("admitting Hot worker: destination differs from frozen placement")
		}
		return nil
	}
	return fmt.Errorf("admitting Hot worker: frozen failure domain is missing")
}

func (r *VmwareCloudFoundationMigrationReconciler) validateHotWorkerSourceOwner(ctx context.Context, m *migrationv1alpha1.VmwareCloudFoundationMigration, n *migrationv1alpha1.NodeMigrationProgress, observed vsphere.VMotionVM, backend vsphere.VMotionReadOnlyBackend) error {
	infra, err := openshift.NewInfrastructureManager(r.ConfigClient).Get(ctx)
	if err != nil {
		return err
	}
	vc, liveServer, err := vmotionSourceVCenter(m, infra)
	if err != nil {
		return err
	}
	if !sameVMotionVCenter(liveServer, m.Status.NodeMigration.FrozenPlan.SourceVCenter) || len(vc.Datacenters) != 1 || vc.Datacenters[0] != m.Status.NodeMigration.FrozenPlan.SourceDatacenter {
		return fmt.Errorf("admitting Hot worker: source vCenter scope changed")
	}
	fds, err := vmotionSourceFailureDomains(m, infra, vc)
	if err != nil {
		return err
	}
	var requests []vsphere.VMotionSourceFailureDomain
	for _, fd := range fds {
		requests = append(requests, vsphere.VMotionSourceFailureDomain{Name: fd.Name, ComputeResourcePath: fd.Topology.ComputeCluster})
	}
	inventory, err := backend.ListVMotionVMInventory(ctx, vc.Server, vc.Datacenters[0], requests, []string{n.VMBIOSUUID})
	if err != nil {
		return err
	}
	if len(inventory.VMs) != 1 || !strings.EqualFold(inventory.VMs[0].BIOSUUID, n.VMBIOSUUID) || inventory.VMs[0].InventoryPath != n.SourceInventoryPath || inventory.VMs[0].ResourcePoolOwner != observed.ResourcePoolOwner {
		return fmt.Errorf("admitting Hot worker: source inventory or VM ownership is ambiguous")
	}
	node, err := r.KubeClient.CoreV1().Nodes().Get(ctx, n.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	fd, err := selectVMotionSourceFailureDomainByOwner(node, observed.ResourcePoolOwner, vc.Server, vc.Datacenters[0], fds, inventory.SourceFailureDomainReferences)
	if err != nil {
		return err
	}
	target, err := mappedVMotionDestination(fd.Name, m.Status.FailureDomainMappings, m.Spec.FailureDomains)
	if err != nil {
		return err
	}
	if target.Name != n.TargetFailureDomain {
		return fmt.Errorf("admitting Hot worker: live source mapping differs from frozen destination")
	}
	return nil
}

func hotWorkerNodeReady(node *corev1.Node) bool {
	for _, c := range node.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// validateHotWorkerPreparation observes reload evidence; unlike preparation it
// cannot delete consumers or repair drift while workers are being disrupted.
func (r *VmwareCloudFoundationMigrationReconciler) validateHotWorkerPreparation(ctx context.Context, m *migrationv1alpha1.VmwareCloudFoundationMigration) error {
	configured, err := r.hasTargetVCenterConfiguration(ctx, m)
	if err != nil {
		return err
	}
	if !configured {
		return fmt.Errorf("admitting Hot worker: shared destination configuration is incomplete")
	}
	checkpoint, err := readPreparationCheckpoint(m)
	if err != nil {
		return err
	}
	revision, err := r.preparationRevision(ctx, m)
	if err != nil {
		return err
	}
	if checkpoint.Revision == "" || checkpoint.Revision != revision {
		return fmt.Errorf("admitting Hot worker: preparation configuration revision changed")
	}
	mcoCount := 0
	for _, original := range checkpoint.Pods {
		if original.UID == "" || original.Name == "" || original.Namespace == "" {
			return fmt.Errorf("admitting Hot worker: consumer checkpoint is incomplete")
		}
		if original.Namespace == mcoNamespace {
			mcoCount++
		}
		pod, err := r.KubeClient.CoreV1().Pods(original.Namespace).Get(ctx, original.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		if pod.UID == original.UID {
			return fmt.Errorf("admitting Hot worker: original consumer has not been replaced")
		}
	}
	if mcoCount == 0 {
		return fmt.Errorf("admitting Hot worker: MCO reload evidence is missing")
	}
	pods, err := r.KubeClient.CoreV1().Pods(mcoNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	ready := 0
	for i := range pods.Items {
		if strings.HasPrefix(pods.Items[i].Name, mcoPodPrefix) && isReadyPreparationPod(&pods.Items[i]) {
			ready++
		}
	}
	if ready < mcoCount {
		return newTransientError(fmt.Errorf("admitting Hot worker: replacement MCO consumers are not Ready"))
	}
	status, err := openshift.NewPodManager(r.KubeClient).CheckVSpherePodsReady(ctx)
	if err != nil {
		return err
	}
	if !status.AllReady {
		return newTransientError(fmt.Errorf("admitting Hot worker: required consumers are not Ready: %s", status.NotReadyReason))
	}
	return nil
}

func formatOperatorStabilityBlockers(summary openshift.OperatorStabilitySummary) string {
	var parts []string
	if len(summary.UnavailableOperators) > 0 {
		parts = append(parts, fmt.Sprintf("unavailable=%s", strings.Join(summary.UnavailableOperators, ", ")))
	}
	if len(summary.ProgressingOperators) > 0 {
		parts = append(parts, fmt.Sprintf("progressing=%s", strings.Join(summary.ProgressingOperators, ", ")))
	}
	if len(summary.DegradedOperators) > 0 {
		parts = append(parts, fmt.Sprintf("degraded=%s", strings.Join(summary.DegradedOperators, ", ")))
	}
	return strings.Join(parts, "; ")
}

func formatPoolConvergenceBlockers(summary openshift.PoolConvergenceSummary) string {
	var parts []string
	if len(summary.NotUpdatedPools) > 0 {
		parts = append(parts, fmt.Sprintf("not updated=%s", strings.Join(summary.NotUpdatedPools, ", ")))
	}
	if len(summary.DegradedPools) > 0 {
		parts = append(parts, fmt.Sprintf("degraded=%s", strings.Join(summary.DegradedPools, ", ")))
	}
	return strings.Join(parts, "; ")
}
