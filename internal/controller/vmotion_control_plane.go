package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/execution"
	"github.com/openshift/vcf-migration-operator/internal/openshift"
	"github.com/openshift/vcf-migration-operator/internal/util"
	"github.com/openshift/vcf-migration-operator/internal/vsphere"
)

const (
	etcdNamespace                = "openshift-etcd"
	vmotionCleanupRestartedAnnot = "migration.openshift.io/vmotion-source-pods-restarted"
)

func (r *VmwareCloudFoundationMigrationReconciler) canRunVMotionExecutionStages(migration *migrationv1alpha1.VmwareCloudFoundationMigration, state migrationv1alpha1.MigrationState) bool {
	if state != migrationv1alpha1.MigrationStateRunning || migration.Status.NodeMigration == nil || migration.Status.NodeMigration.FrozenPlan == nil {
		return false
	}
	if migration.Status.NodeMigration.FrozenPlan.Mode != migrationv1alpha1.VMotionModeHot {
		return false
	}
	// Minimal planning harnesses do not wire execution clients (StorageController,
	// MachineConfigClient, DynamicClient, operator deployment identity). Keep them
	// in the planning-only steady-state loop.
	return r.StorageController != nil && r.MachineConfigClient != nil && r.DynamicClient != nil &&
		r.OperatorNamespace != "" && r.OperatorDeploymentName != ""
}

func (r *VmwareCloudFoundationMigrationReconciler) runVMotionPipeline(ctx context.Context, migration *migrationv1alpha1.VmwareCloudFoundationMigration, baseStatus migrationv1alpha1.VmwareCloudFoundationMigrationStatus, state migrationv1alpha1.MigrationState) (ctrl.Result, error) {
	log := klog.FromContext(ctx)
	if migration.Status.SourceVCenter == "" && migration.Status.NodeMigration != nil && migration.Status.NodeMigration.FrozenPlan != nil {
		sourceServer, err := r.resolveLiveSourceVCenterServer(ctx, migration, false)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("resolving frozen source vCenter: %w", err)
		}
		if sourceServer != "" && !isConfiguredDestination(migration, sourceServer) {
			if err := r.persistSourceVCenter(ctx, migration, sourceServer); err != nil {
				return ctrl.Result{}, fmt.Errorf("persisting frozen source vCenter: %w", err)
			}
		}
	}

	if !isConditionComplete(migration, migrationv1alpha1.ConditionInfrastructurePrepared) {
		if err := r.persistVMotionProgress(ctx, migration, "Executing Hot VMotion migration"); err != nil {
			return ctrl.Result{}, err
		}
		util.SetCondition(migration, migrationv1alpha1.ConditionInfrastructurePrepared, metav1.ConditionTrue, migrationv1alpha1.ReasonCompleted, "VMotion plan frozen and validated")
		if r.Recorder != nil {
			r.Recorder.Eventf(migration, nil, "Normal", migrationv1alpha1.ConditionInfrastructurePrepared, migrationv1alpha1.ConditionInfrastructurePrepared, "VMotion plan frozen and validated")
		}
		if err := r.updateStatus(ctx, migration, baseStatus); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	ctx = r.stateContext(ctx, migration, state)
	type conditionHandler func(context.Context, *migrationv1alpha1.VmwareCloudFoundationMigration) (ctrl.Result, error)
	handlers := map[string]conditionHandler{
		migrationv1alpha1.ConditionStoragePlanned:         r.StorageController.EnsureStoragePlanned,
		migrationv1alpha1.ConditionDestinationInitialized: r.ensureDestinationInitialized,
		migrationv1alpha1.ConditionMultiSiteConfigured:    r.ensureMultiSiteConfigured,
		migrationv1alpha1.ConditionWorkloadMigrated:       r.ensureVMotionWorkloadMigrated,
		migrationv1alpha1.ConditionSourceCleaned:          r.ensureVMotionSourceCleaned,
		migrationv1alpha1.ConditionReady:                  r.ensureReady,
	}

	for _, condType := range conditionOrder {
		if condType == migrationv1alpha1.ConditionInfrastructurePrepared {
			continue
		}
		if isConditionComplete(migration, condType) {
			continue
		}
		handler, ok := handlers[condType]
		if !ok {
			return ctrl.Result{}, fmt.Errorf("no VMotion handler for condition %q", condType)
		}

		log.V(1).Info("processing VMotion condition", "condition", condType)
		if err := execution.Check(ctx); err != nil {
			if errors.Is(err, errExecutionStopped) {
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, err
		}

		result, err := handler(ctx, migration)
		if permissionErr := execution.Check(ctx); permissionErr != nil {
			err = permissionErr
		}
		if errors.Is(err, errExecutionStopped) {
			return ctrl.Result{}, nil
		}
		if err != nil {
			util.SetCondition(migration, condType, metav1.ConditionFalse, reasonForError(err), err.Error())
			if isTransientError(err) {
				log.V(1).Info("VMotion condition waiting for transient blocker", "condition", condType, "reason", err.Error())
			} else {
				log.Error(err, "VMotion condition processing failed", "condition", condType)
				if r.Recorder != nil {
					r.Recorder.Eventf(migration, nil, "Warning", "ConditionFailed", "ConditionFailed", "Condition %s failed: %v", condType, err)
				}
			}
		}
		// Refresh NodeMigration from API server so updateStatus does not
		// overwrite progress already persisted by VMotion action helpers.
		if condType == migrationv1alpha1.ConditionWorkloadMigrated {
			refreshed := &migrationv1alpha1.VmwareCloudFoundationMigration{}
			if getErr := r.Get(ctx, client.ObjectKeyFromObject(migration), refreshed); getErr != nil {
				log.Error(getErr, "failed to refresh VMotion progress before status update")
			} else {
				migration.Status.NodeMigration = refreshed.Status.NodeMigration
				baseStatus.NodeMigration = refreshed.Status.NodeMigration.DeepCopy()
			}
		}
		if statusErr := r.updateStatus(ctx, migration, baseStatus); statusErr != nil {
			log.Error(statusErr, "failed to update VMotion status")
			return ctrl.Result{}, statusErr
		}
		if err != nil {
			if isTransientError(err) {
				return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
			}
			return ctrl.Result{}, err
		}
		return result, nil
	}

	if statusErr := r.updateStatus(ctx, migration, baseStatus); statusErr != nil {
		return ctrl.Result{}, statusErr
	}
	log.Info("VMotion migration complete")
	return ctrl.Result{}, nil
}

func (r *VmwareCloudFoundationMigrationReconciler) persistVMotionProgress(ctx context.Context, migration *migrationv1alpha1.VmwareCloudFoundationMigration, progress string) error {
	if migration.Status.NodeMigration == nil || migration.Status.NodeMigration.Progress == progress {
		return nil
	}
	if err := r.updateVMotionExecution(ctx, migration, func(latest *migrationv1alpha1.VmwareCloudFoundationMigration) (bool, error) {
		if latest.Status.NodeMigration == nil || latest.Status.NodeMigration.Progress == progress {
			return false, nil
		}
		latest.Status.NodeMigration.Progress = progress
		return true, nil
	}); err != nil {
		return err
	}
	migration.Status.NodeMigration.Progress = progress
	return nil
}

func allHotWorkersSucceeded(s *migrationv1alpha1.NodeMigrationStatus) bool {
	if s == nil || s.Workers == nil {
		return false
	}
	for _, n := range s.Workers.Nodes {
		if n.State != migrationv1alpha1.NodeMigrationStateSucceeded {
			return false
		}
	}
	return true
}

func (r *VmwareCloudFoundationMigrationReconciler) ensureVMotionWorkloadMigrated(ctx context.Context, m *migrationv1alpha1.VmwareCloudFoundationMigration) (ctrl.Result, error) {
	condType := migrationv1alpha1.ConditionWorkloadMigrated
	backend := r.vmotionMutationBackend(m)
	if backend == nil {
		return ctrl.Result{RequeueAfter: 15 * time.Second}, fmt.Errorf("executing Hot VMotion: backend is not configured")
	}

	if !allHotWorkersSucceeded(m.Status.NodeMigration) {
		workerNext, err := nextHotWorker(m.Status.NodeMigration)
		if err != nil {
			return ctrl.Result{RequeueAfter: 15 * time.Second}, err
		}
		if workerNext != nil {
			util.SetCondition(m, condType, metav1.ConditionFalse, migrationv1alpha1.ReasonProgressing,
				fmt.Sprintf("Relocating worker node %s via Hot VMotion", workerNext.Name))
			return r.reconcileHotWorkers(ctx, m, backend, r.OperatorNamespace, r.OperatorDeploymentName)
		}
	}

	cpNext, err := nextHotControlPlane(m.Status.NodeMigration)
	if err != nil {
		return ctrl.Result{RequeueAfter: 15 * time.Second}, err
	}
	if cpNext != nil {
		util.SetCondition(m, condType, metav1.ConditionFalse, migrationv1alpha1.ReasonProgressing,
			fmt.Sprintf("Relocating control-plane node %s via Hot VMotion", cpNext.Name))
		return r.reconcileHotControlPlane(ctx, m, backend, r.OperatorNamespace, r.OperatorDeploymentName)
	}

	if hasUnresolvedVMotionAction(m) {
		return ctrl.Result{RequeueAfter: 15 * time.Second}, fmt.Errorf("completing VMotion workload migration: unresolved action or intervention remains")
	}

	util.SetCondition(m, condType, metav1.ConditionTrue, migrationv1alpha1.ReasonCompleted, "All worker and control-plane nodes relocated via Hot VMotion")
	if r.Recorder != nil {
		r.Recorder.Eventf(m, nil, "Normal", condType, condType, "All worker and control-plane nodes relocated via Hot VMotion")
	}
	return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
}

func nextHotControlPlane(s *migrationv1alpha1.NodeMigrationStatus) (*migrationv1alpha1.NodeMigrationProgress, error) {
	if s == nil || s.ControlPlane == nil {
		return nil, fmt.Errorf("selecting Hot control-plane node: frozen control-plane list is missing")
	}
	if s.Workers != nil {
		for _, n := range s.Workers.Nodes {
			if n.State != migrationv1alpha1.NodeMigrationStateSucceeded {
				return nil, fmt.Errorf("selecting Hot control-plane node: worker %q is in state %q (all workers must succeed first)", n.Name, n.State)
			}
		}
	}
	var active *migrationv1alpha1.NodeMigrationProgress
	var pending []*migrationv1alpha1.NodeMigrationProgress
	for i := range s.ControlPlane.Nodes {
		n := &s.ControlPlane.Nodes[i]
		if n.RequestedMode != migrationv1alpha1.VMotionModeHot {
			return nil, fmt.Errorf("selecting Hot control-plane node %q: frozen mode is not Hot", n.Name)
		}
		switch n.State {
		case migrationv1alpha1.NodeMigrationStatePending:
			pending = append(pending, n)
		case migrationv1alpha1.NodeMigrationStatePreparing, migrationv1alpha1.NodeMigrationStateAborting, migrationv1alpha1.NodeMigrationStateMigrating, migrationv1alpha1.NodeMigrationStateWaitingForNode:
			if active != nil {
				return nil, fmt.Errorf("selecting Hot control-plane node: multiple control-plane nodes are in flight")
			}
			active = n
		case migrationv1alpha1.NodeMigrationStateSucceeded:
		default:
			return nil, fmt.Errorf("selecting Hot control-plane node %q: state %q blocks progression", n.Name, n.State)
		}
	}
	if active != nil {
		return active, nil
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].Name < pending[j].Name })
	if len(pending) == 0 {
		return nil, nil
	}
	return pending[0], nil
}

func (r *VmwareCloudFoundationMigrationReconciler) reconcileHotControlPlane(ctx context.Context, m *migrationv1alpha1.VmwareCloudFoundationMigration, backend vsphere.VMotionBackend, namespace, deployment string) (ctrl.Result, error) {
	wait := ctrl.Result{RequeueAfter: 15 * time.Second}
	if backend == nil {
		return wait, fmt.Errorf("reconciling Hot control plane: backend is missing")
	}
	if err := validateHotWorkerExecution(m); err != nil {
		return wait, err
	}
	s := m.Status.NodeMigration
	n, err := nextHotControlPlane(s)
	if err != nil {
		return wait, err
	}
	if n == nil {
		if hasUnresolvedVMotionAction(m) {
			return wait, fmt.Errorf("reconciling Hot control plane: unresolved action remains after control-plane completion")
		}
		return ctrl.Result{}, nil
	}
	if a := s.ActiveAction; a != nil && !terminalVMotionObservation(a.ObservationState) {
		if a.NodeName != n.Name || a.Kind != migrationv1alpha1.NodeMigrationActionRelocateVM {
			return wait, fmt.Errorf("reconciling Hot control plane: another action owns execution")
		}
		return wait, r.observeVMotionAction(ctx, m, backend)
	}
	if s.Intervention != nil {
		return wait, nil
	}
	if m.Spec.State != migrationv1alpha1.MigrationStateRunning || !m.DeletionTimestamp.IsZero() {
		return wait, nil
	}
	if err := validateVMotionSelection(m.Spec.NodeMigration); err != nil {
		return wait, err
	}
	if m.Spec.NodeMigration.ControlPlane.VMotion.Mode != s.FrozenPlan.Mode {
		return wait, fmt.Errorf("reconciling Hot control plane: selected mode changed")
	}
	ctx = r.hotWorkerContext(ctx, m)
	if err := execution.Check(ctx); err != nil {
		return wait, err
	}
	if n.State == migrationv1alpha1.NodeMigrationStateAborting {
		return wait, r.finishHotWorkerAbort(ctx, m, n)
	}
	if n.RelocationOutcome != nil {
		if !hasBoundHotWorkerRelocation(s, n) {
			return wait, fmt.Errorf("reconciling Hot control plane: relocation success is not bound to active action")
		}
		return wait, r.recoverHotWorker(ctx, m, n, backend)
	}
	if n.State == migrationv1alpha1.NodeMigrationStateMigrating || n.State == migrationv1alpha1.NodeMigrationStateWaitingForNode {
		return wait, fmt.Errorf("reconciling Hot control plane: operation evidence is missing; refusing replay")
	}
	if err := r.admitHotControlPlane(ctx, m, n, backend, namespace, deployment); err != nil {
		if n.State == migrationv1alpha1.NodeMigrationStatePreparing {
			return wait, r.handleHotPreparingAdmissionError(ctx, m, n, err)
		}
		return wait, err
	}
	if n.State == migrationv1alpha1.NodeMigrationStatePending {
		return wait, r.updateHotWorker(ctx, m, n, func(current *migrationv1alpha1.NodeMigrationProgress) {
			now := metav1.Now()
			current.State = migrationv1alpha1.NodeMigrationStatePreparing
			current.StartedAt = &now
			current.LastTransitionTime = &now
		})
	}
	return r.relocateHotControlPlane(ctx, m, n, backend, namespace, deployment)
}

func (r *VmwareCloudFoundationMigrationReconciler) admitHotControlPlane(ctx context.Context, m *migrationv1alpha1.VmwareCloudFoundationMigration, n *migrationv1alpha1.NodeMigrationProgress, backend vsphere.VMotionReadOnlyBackend, namespace, deployment string) error {
	if err := r.admitHotWorker(ctx, m, n, backend, namespace, deployment); err != nil {
		return err
	}
	return r.checkControlPlaneHealth(ctx, m)
}

func (r *VmwareCloudFoundationMigrationReconciler) relocateHotControlPlane(ctx context.Context, m *migrationv1alpha1.VmwareCloudFoundationMigration, n *migrationv1alpha1.NodeMigrationProgress, backend vsphere.VMotionBackend, namespace, deployment string) (ctrl.Result, error) {
	wait := ctrl.Result{RequeueAfter: 15 * time.Second}
	manager := openshift.NewNodeMigrationManager(r.KubeClient)
	cordonCtx, cordonCancel := context.WithTimeout(ctx, vmotionReadTimeout)
	err := manager.Cordon(cordonCtx, n.Name, n.NodeUID, m.Status.NodeMigration.ExecutionID)
	cordonCancel()
	if err != nil {
		return wait, err
	}
	drainCtx, drainCancel := context.WithTimeout(ctx, vmotionReadTimeout)
	drained, err := manager.Drain(drainCtx, n.Name, n.NodeUID)
	drainCancel()
	if err != nil || !drained {
		return wait, err
	}
	if err := r.admitHotControlPlane(ctx, m, n, backend, namespace, deployment); err != nil {
		return wait, r.handleHotPreparingAdmissionError(ctx, m, n, err)
	}
	reDrainCtx, reDrainCancel := context.WithTimeout(ctx, vmotionReadTimeout)
	drained, err = manager.Drain(reDrainCtx, n.Name, n.NodeUID)
	reDrainCancel()
	if err != nil || !drained {
		return wait, err
	}
	if err := r.submitVMotionAction(ctx, m, n.Name, migrationv1alpha1.NodeMigrationActionRelocateVM, backend); err != nil {
		return wait, err
	}
	return wait, nil
}

// checkControlPlaneHealth verifies all three frozen control-plane nodes are
// Ready, all three etcd static pods are Running and Ready on those exact nodes,
// and core control-plane ClusterOperators are healthy (Available && !Degraded).
// Hot VMotion control-plane relocation intentionally supports only standard HA
// clusters with three dedicated control-plane nodes (enforced by
// validateVMotionNodeRoles during planning); SingleReplica, DualReplica,
// compact, and External topologies are out of scope.
func (r *VmwareCloudFoundationMigrationReconciler) checkControlPlaneHealth(ctx context.Context, m *migrationv1alpha1.VmwareCloudFoundationMigration) error {
	ctx, cancel := context.WithTimeout(ctx, vmotionReadTimeout)
	defer cancel()
	s := m.Status.NodeMigration
	if s == nil || s.ControlPlane == nil || len(s.ControlPlane.Nodes) != 3 {
		return fmt.Errorf("checking control-plane health: expected exactly 3 frozen control-plane nodes")
	}

	expectedNodes := make(map[string]migrationv1alpha1.NodeMigrationProgress, 3)
	for _, cp := range s.ControlPlane.Nodes {
		expectedNodes[cp.Name] = cp
	}

	nodes, err := r.KubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("checking control-plane health: listing nodes: %w", err)
	}
	readyCP := 0
	for i := range nodes.Items {
		node := &nodes.Items[i]
		frozen, ok := expectedNodes[node.Name]
		if !ok {
			continue
		}
		if node.UID != frozen.NodeUID || node.Spec.ProviderID != frozen.ProviderID {
			return fmt.Errorf("checking control-plane health: node %q identity drifted", node.Name)
		}
		if !hotWorkerNodeReady(node) {
			return newTransientError(fmt.Errorf("checking control-plane health: node %q is not Ready", node.Name))
		}
		readyCP++
	}
	if readyCP != 3 {
		return fmt.Errorf("checking control-plane health: found %d of 3 Ready control-plane nodes", readyCP)
	}

	pods, err := r.KubeClient.CoreV1().Pods(etcdNamespace).List(ctx, metav1.ListOptions{LabelSelector: "app=etcd"})
	if err != nil {
		return fmt.Errorf("checking control-plane health: listing etcd pods: %w", err)
	}
	readyEtcdByNode := make(map[string]bool, 3)
	for i := range pods.Items {
		pod := &pods.Items[i]
		if _, ok := expectedNodes[pod.Spec.NodeName]; !ok {
			continue
		}
		if pod.Annotations[corev1.MirrorPodAnnotationKey] == "" {
			continue
		}
		if pod.DeletionTimestamp == nil && pod.Status.Phase == corev1.PodRunning && isPodReady(pod) {
			readyEtcdByNode[pod.Spec.NodeName] = true
		}
	}
	if len(readyEtcdByNode) != 3 {
		return newTransientError(fmt.Errorf("checking control-plane health: only %d of 3 etcd pods are Ready on planned control-plane nodes", len(readyEtcdByNode)))
	}

	opMgr := openshift.NewOperatorManager(r.ConfigClient)
	for _, name := range []string{"etcd", "kube-apiserver", "kube-controller-manager", "kube-scheduler", "machine-config"} {
		healthy, msg, err := opMgr.IsOperatorHealthy(ctx, name)
		if err != nil {
			return fmt.Errorf("checking control-plane health: operator %s: %w", name, err)
		}
		if !healthy {
			return newTransientError(fmt.Errorf("checking control-plane health: operator %s is unhealthy: %s", name, msg))
		}
	}
	return nil
}

func isPodReady(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func (r *VmwareCloudFoundationMigrationReconciler) ensureVMotionSourceCleaned(ctx context.Context, m *migrationv1alpha1.VmwareCloudFoundationMigration) (ctrl.Result, error) {
	backend := r.vmotionReadBackend(m)
	if err := r.validateVMotionCleanupGuards(ctx, m, backend); err != nil {
		return ctrl.Result{RequeueAfter: 15 * time.Second}, err
	}

	// Ensure source vCenter identity is bound to the frozen source before cleanup.
	if m.Status.SourceVCenter == "" {
		sourceServer, err := r.resolveLiveSourceVCenterServer(ctx, m, true)
		if err != nil {
			return ctrl.Result{RequeueAfter: 15 * time.Second}, fmt.Errorf("resolving source vCenter for cleanup: %w", err)
		}
		if err := r.persistSourceVCenter(ctx, m, sourceServer); err != nil {
			return ctrl.Result{RequeueAfter: 15 * time.Second}, fmt.Errorf("persisting source vCenter for cleanup: %w", err)
		}
	}

	if m.Annotations[vmotionCleanupRestartedAnnot] == m.Status.NodeMigration.ExecutionID {
		return r.finishVMotionSourceCleanedWithoutRestart(ctx, m)
	}

	res, err := r.ensureSourceCleaned(ctx, m)
	if err != nil {
		return res, err
	}
	if err := r.recordVMotionCleanupPodRestart(ctx, m); err != nil {
		klog.FromContext(ctx).Error(err, "failed to record VMotion source cleanup pod restart marker")
	}
	return res, nil
}

func (r *VmwareCloudFoundationMigrationReconciler) recordVMotionCleanupPodRestart(ctx context.Context, m *migrationv1alpha1.VmwareCloudFoundationMigration) error {
	latest := &migrationv1alpha1.VmwareCloudFoundationMigration{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(m), latest); err != nil {
		return err
	}
	if latest.Annotations == nil {
		latest.Annotations = map[string]string{}
	}
	latest.Annotations[vmotionCleanupRestartedAnnot] = m.Status.NodeMigration.ExecutionID
	return r.Update(ctx, latest)
}

func (r *VmwareCloudFoundationMigrationReconciler) finishVMotionSourceCleanedWithoutRestart(ctx context.Context, m *migrationv1alpha1.VmwareCloudFoundationMigration) (ctrl.Result, error) {
	podMgr := openshift.NewPodManager(r.KubeClient)
	podStatus, err := podMgr.CheckVSpherePodsReady(ctx)
	if err != nil {
		return ctrl.Result{RequeueAfter: 15 * time.Second}, fmt.Errorf("checking vSphere pods ready after cleanup: %w", err)
	}
	if !podStatus.AllReady {
		return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
	}
	util.SetCondition(m, migrationv1alpha1.ConditionSourceCleaned, metav1.ConditionTrue, migrationv1alpha1.ReasonCompleted, "Source vCenter removed from cluster configuration")
	return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
}

// validateVMotionCleanupGuards enforces design §11 before removing source
// vCenter configuration, credentials, or entries.
func (r *VmwareCloudFoundationMigrationReconciler) validateVMotionCleanupGuards(ctx context.Context, m *migrationv1alpha1.VmwareCloudFoundationMigration, backend vsphere.VMotionReadOnlyBackend) error {
	if !sameVMotionExecution(m, m) {
		return fmt.Errorf("validating VMotion cleanup guards: frozen execution identity is incomplete")
	}
	if m.Spec.State != migrationv1alpha1.MigrationStateRunning || !m.DeletionTimestamp.IsZero() {
		return fmt.Errorf("validating VMotion cleanup guards: migration must be Running and not deleting")
	}
	s := m.Status.NodeMigration
	if s.Intervention != nil {
		return fmt.Errorf("validating VMotion cleanup guards: unresolved intervention blocks source cleanup")
	}
	if hasUnresolvedVMotionAction(m) {
		return fmt.Errorf("validating VMotion cleanup guards: active or unresolved VM action blocks source cleanup")
	}
	if isConfiguredDestination(m, s.FrozenPlan.SourceVCenter) {
		return fmt.Errorf("validating VMotion cleanup guards: frozen source %q matches configured destination", s.FrozenPlan.SourceVCenter)
	}
	if m.Status.SourceVCenter != "" && isConfiguredDestination(m, m.Status.SourceVCenter) {
		return fmt.Errorf("validating VMotion cleanup guards: status sourceVCenter %q matches configured destination", m.Status.SourceVCenter)
	}
	if err := r.validateHotWorkerIdentities(ctx, m); err != nil {
		return fmt.Errorf("validating VMotion cleanup guards: %w", err)
	}
	if backend == nil {
		return fmt.Errorf("validating VMotion cleanup guards: observation backend is not configured")
	}

	readCtx, cancel := context.WithTimeout(ctx, vmotionReadTimeout)
	defer cancel()
	for _, role := range []*migrationv1alpha1.RoleMigrationStatus{s.Workers, s.ControlPlane} {
		if role == nil {
			return fmt.Errorf("validating VMotion cleanup guards: frozen role status is missing")
		}
		for i := range role.Nodes {
			n := &role.Nodes[i]
			if n.State != migrationv1alpha1.NodeMigrationStateSucceeded {
				return fmt.Errorf("validating VMotion cleanup guards: node %q is in state %q (not Succeeded)", n.Name, n.State)
			}
			observed, err := backend.InspectVM(readCtx, s.FrozenPlan.DestinationVCenter, n.TargetDatacenter, n.VMBIOSUUID)
			if err != nil {
				return fmt.Errorf("validating VMotion cleanup guards: inspecting destination VM for %q: %w", n.Name, err)
			}
			if err := validateHotWorkerPlacement(n, s.FrozenPlan.DestinationVCenter, observed); err != nil {
				return fmt.Errorf("validating VMotion cleanup guards: destination placement for %q: %w", n.Name, err)
			}
		}
	}
	return nil
}

// vmotionRoleForNode returns the RoleMigrationStatus slice owner for nodeName.
func vmotionRoleForNode(s *migrationv1alpha1.NodeMigrationStatus, nodeName string) *migrationv1alpha1.RoleMigrationStatus {
	if s == nil {
		return nil
	}
	for _, role := range []*migrationv1alpha1.RoleMigrationStatus{s.Workers, s.ControlPlane} {
		if role == nil {
			continue
		}
		for i := range role.Nodes {
			if role.Nodes[i].Name == nodeName {
				return role
			}
		}
	}
	return nil
}

func (r *VmwareCloudFoundationMigrationReconciler) resolveLiveSourceVCenterServer(ctx context.Context, m *migrationv1alpha1.VmwareCloudFoundationMigration, allowAbsent bool) (string, error) {
	if m == nil || m.Status.NodeMigration == nil || m.Status.NodeMigration.FrozenPlan == nil {
		return "", fmt.Errorf("resolving live source vCenter: frozen plan is missing")
	}
	frozenSource := m.Status.NodeMigration.FrozenPlan.SourceVCenter
	if r.ConfigClient == nil {
		return frozenSource, nil
	}
	infra, err := openshift.NewInfrastructureManager(r.ConfigClient).Get(ctx)
	if err != nil {
		return "", fmt.Errorf("reading Infrastructure for source vCenter: %w", err)
	}
	_, liveServer, err := vmotionSourceVCenter(m, infra)
	if err != nil {
		if allowAbsent && errors.Is(err, errVMotionSourceNotInInfrastructure) {
			return frozenSource, nil
		}
		return "", err
	}
	if liveServer != "" {
		return liveServer, nil
	}
	return frozenSource, nil
}

func sameVMotionRoleStates(a, b *migrationv1alpha1.NodeMigrationStatus) bool {
	if a == nil || b == nil {
		return a == b
	}
	return reflect.DeepEqual(a.Workers, b.Workers) && reflect.DeepEqual(a.ControlPlane, b.ControlPlane)
}
