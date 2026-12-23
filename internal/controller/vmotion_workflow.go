package controller

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/execution"
	"github.com/openshift/vcf-migration-operator/internal/openshift"
	"github.com/openshift/vcf-migration-operator/internal/vsphere"
)

// reconcileHotWorkers is intentionally private and not called by the public
// planning-only selector. It completes workers only, never the whole migration.
// Bound post-cordon transient admission waits during Preparing so an
// operator/PDB deadlock caused by the drain cannot hold a node cordoned
// indefinitely.
const vmotionPreparingTimeout = 30 * time.Minute

func isHotPreparingDeadlineExceeded(n *migrationv1alpha1.NodeMigrationProgress) bool {
	return n.StartedAt == nil || time.Since(n.StartedAt.Time) > vmotionPreparingTimeout
}

func (r *VmwareCloudFoundationMigrationReconciler) handleHotPreparingAdmissionError(ctx context.Context, m *migrationv1alpha1.VmwareCloudFoundationMigration, n *migrationv1alpha1.NodeMigrationProgress, err error) error {
	if isTransientError(err) && !isHotPreparingDeadlineExceeded(n) {
		return err
	}
	return r.beginHotWorkerAbort(ctx, m, n, err)
}

func (r *VmwareCloudFoundationMigrationReconciler) reconcileHotWorkers(ctx context.Context, m *migrationv1alpha1.VmwareCloudFoundationMigration, backend vsphere.VMotionBackend, namespace, deployment string) (ctrl.Result, error) {
	wait := ctrl.Result{RequeueAfter: 15 * time.Second}
	if backend == nil {
		return wait, fmt.Errorf("reconciling Hot workers: backend is missing")
	}
	if err := validateHotWorkerExecution(m); err != nil {
		return wait, err
	}
	s := m.Status.NodeMigration
	n, err := nextHotWorker(s)
	if err != nil {
		return wait, err
	}
	if n == nil {
		if hasUnresolvedVMotionAction(m) {
			return wait, fmt.Errorf("reconciling Hot workers: unresolved action remains after worker completion")
		}
		return ctrl.Result{}, nil
	}
	if a := s.ActiveAction; a != nil && !terminalVMotionObservation(a.ObservationState) {
		if a.NodeName != n.Name || a.Kind != migrationv1alpha1.NodeMigrationActionRelocateVM {
			return wait, fmt.Errorf("reconciling Hot workers: another action owns execution")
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
	if m.Spec.NodeMigration.Workers.VMotion.Mode != s.FrozenPlan.Mode {
		return wait, fmt.Errorf("reconciling Hot workers: selected mode changed")
	}
	ctx = r.hotWorkerContext(ctx, m)
	if err := execution.Check(ctx); err != nil {
		return wait, err
	}
	if s.ActiveAction == nil && allHotWorkersPending(s) && !hotWorkerPreparationRecorded(m) {
		return wait, r.prepareHotWorkers(ctx, m)
	}
	if n.State == migrationv1alpha1.NodeMigrationStateAborting {
		return wait, r.finishHotWorkerAbort(ctx, m, n)
	}
	if n.RelocationOutcome != nil {
		if !hasBoundHotWorkerRelocation(s, n) {
			return wait, fmt.Errorf("reconciling Hot workers: relocation success is not bound to active action")
		}
		return wait, r.recoverHotWorker(ctx, m, n, backend)
	}
	if n.State == migrationv1alpha1.NodeMigrationStateMigrating || n.State == migrationv1alpha1.NodeMigrationStateWaitingForNode {
		return wait, fmt.Errorf("reconciling Hot workers: operation evidence is missing; refusing replay")
	}
	if err := r.admitHotWorker(ctx, m, n, backend, namespace, deployment); err != nil {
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
	return r.relocateHotWorker(ctx, m, n, backend, namespace, deployment)
}

func validateHotWorkerExecution(m *migrationv1alpha1.VmwareCloudFoundationMigration) error {
	if !sameVMotionExecution(m, m) {
		return fmt.Errorf("reconciling Hot workers: frozen execution identity is incomplete")
	}
	if m.Status.NodeMigration.FrozenPlan.Mode != migrationv1alpha1.VMotionModeHot {
		return fmt.Errorf("reconciling Hot workers: only Hot mode is supported")
	}
	if hasVMotionAction(m) {
		return validateVMotionActionIdentity(m)
	}
	return nil
}

func (r *VmwareCloudFoundationMigrationReconciler) hotWorkerContext(ctx context.Context, m *migrationv1alpha1.VmwareCloudFoundationMigration) context.Context {
	return execution.WithCheck(ctx, func(checkCtx context.Context) error {
		readCtx, cancel := context.WithTimeout(checkCtx, vmotionReadTimeout)
		defer cancel()
		latest := &migrationv1alpha1.VmwareCloudFoundationMigration{}
		if err := r.permissionReader().Get(readCtx, client.ObjectKeyFromObject(m), latest); err != nil {
			return err
		}
		if !sameVMotionExecution(m, latest) || !canClaimVMotionAction(latest, m) || !sameVMotionRoleStates(latest.Status.NodeMigration, m.Status.NodeMigration) {
			return errExecutionStopped
		}
		return nil
	})
}

func (r *VmwareCloudFoundationMigrationReconciler) relocateHotWorker(ctx context.Context, m *migrationv1alpha1.VmwareCloudFoundationMigration, n *migrationv1alpha1.NodeMigrationProgress, backend vsphere.VMotionBackend, namespace, deployment string) (ctrl.Result, error) {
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
	// Repeat admission after eviction; no status transition separates this check
	// from the durable claim. Only the claim owner can submit the relocation.
	if err := r.admitHotWorker(ctx, m, n, backend, namespace, deployment); err != nil {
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

func (r *VmwareCloudFoundationMigrationReconciler) beginHotWorkerAbort(ctx context.Context, m *migrationv1alpha1.VmwareCloudFoundationMigration, n *migrationv1alpha1.NodeMigrationProgress, cause error) error {
	klog.FromContext(ctx).Error(cause, "aborting Hot worker before relocation", "node", n.Name)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), vmotionReadTimeout)
	defer cancel()
	return r.updateHotWorker(ctx, m, n, func(current *migrationv1alpha1.NodeMigrationProgress) {
		now := metav1.Now()
		current.State = migrationv1alpha1.NodeMigrationStateAborting
		current.LastTransitionTime = &now
		current.Message = "pre-claim admission failed; restoring owned scheduling before stopping"
	})
}

func (r *VmwareCloudFoundationMigrationReconciler) finishHotWorkerAbort(ctx context.Context, m *migrationv1alpha1.VmwareCloudFoundationMigration, n *migrationv1alpha1.NodeMigrationProgress) error {
	if n.RelocationOutcome != nil || (m.Status.NodeMigration.ActiveAction != nil && m.Status.NodeMigration.ActiveAction.NodeName == n.Name) {
		return fmt.Errorf("aborting Hot worker: action evidence forbids pre-claim abort")
	}
	if err := openshift.NewNodeMigrationManager(r.KubeClient).RestoreScheduling(ctx, n.Name, n.NodeUID, m.Status.NodeMigration.ExecutionID, n.OriginalSchedulingState == migrationv1alpha1.NodeMigrationSchedulingStateSchedulable); err != nil {
		return err
	}
	return r.updateHotWorker(ctx, m, n, func(current *migrationv1alpha1.NodeMigrationProgress) {
		now := metav1.Now()
		current.State = migrationv1alpha1.NodeMigrationStateFailed
		current.CompletedAt = &now
		current.LastTransitionTime = &now
		current.Message = "pre-claim admission aborted; scheduling restored if owned; create a new execution after correcting admission"
	})
}

func (r *VmwareCloudFoundationMigrationReconciler) prepareHotWorkers(ctx context.Context, m *migrationv1alpha1.VmwareCloudFoundationMigration) error {
	if err := r.validateHotWorkerIdentities(ctx, m); err != nil {
		return err
	}
	before := m.DeepCopy()
	if _, err := r.ensureMultiSiteConfigured(ctx, m); err != nil {
		return err
	}
	if reflect.DeepEqual(before.Status.Conditions, m.Status.Conditions) {
		return nil
	}
	return r.updateVMotionExecution(ctx, m, func(latest *migrationv1alpha1.VmwareCloudFoundationMigration) (bool, error) {
		if !canClaimVMotionAction(latest, before) || !reflect.DeepEqual(latest.Status.Conditions, before.Status.Conditions) {
			return false, fmt.Errorf("recording Hot worker preparation: execution changed")
		}
		latest.Status.Conditions = m.Status.Conditions
		return true, nil
	})
}

func allHotWorkersPending(s *migrationv1alpha1.NodeMigrationStatus) bool {
	for _, n := range s.Workers.Nodes {
		if n.State != migrationv1alpha1.NodeMigrationStatePending {
			return false
		}
	}
	return true
}

func hotWorkerPreparationRecorded(m *migrationv1alpha1.VmwareCloudFoundationMigration) bool {
	checkpoint, err := readPreparationCheckpoint(m)
	if err != nil || !hasMCOCheckpoint(checkpoint) {
		return false
	}
	for _, c := range m.Status.Conditions {
		if c.Type == migrationv1alpha1.ConditionMultiSiteConfigured {
			return c.Status == metav1.ConditionTrue && c.ObservedGeneration == m.Generation
		}
	}
	return false
}

func nextHotWorker(s *migrationv1alpha1.NodeMigrationStatus) (*migrationv1alpha1.NodeMigrationProgress, error) {
	if s.Workers == nil {
		return nil, fmt.Errorf("selecting Hot worker: frozen worker list is missing")
	}
	if s.ControlPlane != nil {
		for _, n := range s.ControlPlane.Nodes {
			if n.State != migrationv1alpha1.NodeMigrationStatePending && n.State != migrationv1alpha1.NodeMigrationStateSucceeded {
				return nil, fmt.Errorf("selecting Hot worker: control-plane work is in flight or failed")
			}
		}
	}
	var active *migrationv1alpha1.NodeMigrationProgress
	var pending []*migrationv1alpha1.NodeMigrationProgress
	for i := range s.Workers.Nodes {
		n := &s.Workers.Nodes[i]
		if n.RequestedMode != migrationv1alpha1.VMotionModeHot {
			return nil, fmt.Errorf("selecting Hot worker %q: frozen mode is not Hot", n.Name)
		}
		switch n.State {
		case migrationv1alpha1.NodeMigrationStatePending:
			pending = append(pending, n)
		case migrationv1alpha1.NodeMigrationStatePreparing, migrationv1alpha1.NodeMigrationStateAborting, migrationv1alpha1.NodeMigrationStateMigrating, migrationv1alpha1.NodeMigrationStateWaitingForNode:
			if active != nil {
				return nil, fmt.Errorf("selecting Hot worker: multiple workers are in flight")
			}
			active = n
		case migrationv1alpha1.NodeMigrationStateSucceeded:
		default:
			return nil, fmt.Errorf("selecting Hot worker %q: state %q blocks progression", n.Name, n.State)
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

func (r *VmwareCloudFoundationMigrationReconciler) updateHotWorker(ctx context.Context, expected *migrationv1alpha1.VmwareCloudFoundationMigration, node *migrationv1alpha1.NodeMigrationProgress, change func(*migrationv1alpha1.NodeMigrationProgress)) error {
	if err := execution.Check(ctx); err != nil {
		return err
	}
	err := r.updateVMotionExecution(ctx, expected, func(latest *migrationv1alpha1.VmwareCloudFoundationMigration) (bool, error) {
		current := vmotionActionNode(latest.Status.NodeMigration, node.Name)
		if !canClaimVMotionAction(latest, expected) || !reflect.DeepEqual(current, node) {
			return false, fmt.Errorf("updating Hot worker: execution or progress changed")
		}
		change(current)
		role := vmotionRoleForNode(latest.Status.NodeMigration, node.Name)
		if role == nil {
			return false, fmt.Errorf("updating Hot node %q: role status not found", node.Name)
		}
		role.Succeeded, role.InProgress, role.Pending, role.Failed = 0, 0, 0, 0
		for _, n := range role.Nodes {
			switch n.State {
			case migrationv1alpha1.NodeMigrationStateSucceeded:
				role.Succeeded++
			case migrationv1alpha1.NodeMigrationStatePending:
				role.Pending++
			case migrationv1alpha1.NodeMigrationStateFailed:
				role.Failed++
			default:
				role.InProgress++
			}
		}
		if role.Succeeded > 0 {
			role.ObservedMode = migrationv1alpha1.VMotionModeHot
		}
		return true, nil
	})
	if err == nil && r.Recorder != nil {
		r.Recorder.Eventf(expected, nil, "Normal", "HotWorkerProgress", "WorkerProgress", "Recorded Hot worker progress for %s", node.Name)
	}
	return err
}

func (r *VmwareCloudFoundationMigrationReconciler) expireHotWorkerRecovery(ctx context.Context, m *migrationv1alpha1.VmwareCloudFoundationMigration, n *migrationv1alpha1.NodeMigrationProgress) error {
	err := r.updateVMotionExecution(ctx, m, func(latest *migrationv1alpha1.VmwareCloudFoundationMigration) (bool, error) {
		if !canClaimVMotionAction(latest, m) || !sameVMotionNodeProgress(vmotionActionNode(latest.Status.NodeMigration, n.Name), n) {
			return false, errExecutionStopped
		}
		setVMotionIntervention(latest.Status.NodeMigration, "WorkerRecoveryDeadlineExceeded", metav1.Now())
		return true, nil
	})
	if err == nil && r.Recorder != nil {
		r.Recorder.Eventf(m, nil, "Warning", "WorkerRecoveryDeadlineExceeded", "WorkerRecovery", "Hot worker %s requires recovery intervention", n.Name)
	}
	return err
}

func sameVMotionNodeProgress(a, b *migrationv1alpha1.NodeMigrationProgress) bool {
	if a == nil || b == nil {
		return a == b
	}
	ac, bc := a.DeepCopy(), b.DeepCopy()
	if ac.RecoveryStartedAt != nil && bc.RecoveryStartedAt != nil {
		if !ac.RecoveryStartedAt.Time.UTC().Truncate(time.Microsecond).Equal(bc.RecoveryStartedAt.Time.UTC().Truncate(time.Microsecond)) {
			return false
		}
		ac.RecoveryStartedAt, bc.RecoveryStartedAt = nil, nil
	}
	return reflect.DeepEqual(ac, bc)
}

func (r *VmwareCloudFoundationMigrationReconciler) recoverHotWorker(ctx context.Context, m *migrationv1alpha1.VmwareCloudFoundationMigration, n *migrationv1alpha1.NodeMigrationProgress, backend vsphere.VMotionReadOnlyBackend) error {
	if n.RecoveryStartedAt == nil {
		return r.updateHotWorker(ctx, m, n, func(current *migrationv1alpha1.NodeMigrationProgress) {
			boundary := metav1.NewMicroTime(time.Now().UTC().Truncate(time.Microsecond).Add(time.Microsecond))
			now := metav1.Now()
			current.RecoveryStartedAt = &boundary
			current.State = migrationv1alpha1.NodeMigrationStateWaitingForNode
			current.LastTransitionTime = &now
		})
	}
	if time.Since(n.RecoveryStartedAt.Time) > vmotionActionTimeout {
		return r.expireHotWorkerRecovery(ctx, m, n)
	}
	readCtx, cancel := context.WithTimeout(ctx, vmotionReadTimeout)
	defer cancel()
	observed, err := backend.InspectVM(readCtx, m.Status.NodeMigration.FrozenPlan.DestinationVCenter, n.TargetDatacenter, n.VMBIOSUUID)
	if err != nil {
		return err
	}
	if err := validateHotWorkerPlacement(n, m.Status.NodeMigration.FrozenPlan.DestinationVCenter, observed); err != nil {
		return err
	}
	node, err := r.KubeClient.CoreV1().Nodes().Get(ctx, n.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	lease, err := r.KubeClient.CoordinationV1().Leases("kube-node-lease").Get(ctx, n.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	expectedRole := vmotionWorkerRole
	if vmotionRoleForNode(m.Status.NodeMigration, n.Name) == m.Status.NodeMigration.ControlPlane {
		expectedRole = vmotionControlPlaneRole
	}
	if err := validateHotNodeLease(n, expectedRole, node, lease); err != nil {
		return err
	}
	if n.RecoveryLeaseUID == "" {
		return r.updateHotWorker(ctx, m, n, func(current *migrationv1alpha1.NodeMigrationProgress) {
			now := metav1.Now()
			current.RecoveryLeaseUID = lease.UID
			current.RecoveryLeaseRenewTime = lease.Spec.RenewTime.DeepCopy()
			current.State = migrationv1alpha1.NodeMigrationStateWaitingForNode
			current.LastTransitionTime = &now
			current.TargetInventoryPath = observed.InventoryPath
		})
	}
	ready, err := hotNodeRecovered(n, expectedRole, node, lease)
	if err != nil || !ready {
		return err
	}
	if expectedRole == vmotionControlPlaneRole {
		if err := r.checkControlPlaneHealth(ctx, m); err != nil {
			return err
		}
	}
	if time.Since(n.RecoveryStartedAt.Time) > vmotionActionTimeout {
		return r.expireHotWorkerRecovery(ctx, m, n)
	}
	if err := openshift.NewNodeMigrationManager(r.KubeClient).RestoreReadyScheduling(ctx, n.Name, n.NodeUID, m.Status.NodeMigration.ExecutionID, n.OriginalSchedulingState == migrationv1alpha1.NodeMigrationSchedulingStateSchedulable); err != nil {
		return err
	}
	node, err = r.KubeClient.CoreV1().Nodes().Get(ctx, n.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	lease, err = r.KubeClient.CoordinationV1().Leases("kube-node-lease").Get(ctx, n.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	ready, err = hotNodeRecovered(n, expectedRole, node, lease)
	if err != nil || !ready {
		return err
	}
	if expectedRole == vmotionControlPlaneRole {
		if err := r.checkControlPlaneHealth(ctx, m); err != nil {
			return err
		}
	}
	if time.Since(n.RecoveryStartedAt.Time) > vmotionActionTimeout {
		return r.expireHotWorkerRecovery(ctx, m, n)
	}
	return r.updateHotWorker(ctx, m, n, func(current *migrationv1alpha1.NodeMigrationProgress) {
		now := metav1.Now()
		current.State = migrationv1alpha1.NodeMigrationStateSucceeded
		current.ObservedMode = migrationv1alpha1.VMotionModeHot
		current.CompletedAt = &now
		current.LastTransitionTime = &now
	})
}
