package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/execution"
	"github.com/openshift/vcf-migration-operator/internal/openshift"
)

const preparationAnnotation = "migration.openshift.io/consumer-reload"

type preparationPod struct {
	Namespace string    `json:"namespace"`
	Name      string    `json:"name"`
	UID       types.UID `json:"uid"`
}

type preparationCheckpoint struct {
	Revision string           `json:"revision"`
	Pods     []preparationPod `json:"pods"`
}

// preparationRevision contains configuration and resource versions, never
// credential bytes. Changes to either credential Secret invalidate the reload.
func (r *VmwareCloudFoundationMigrationReconciler) preparationRevision(ctx context.Context, migration *migrationv1alpha1.VmwareCloudFoundationMigration) (string, error) {
	infra, err := openshift.NewInfrastructureManager(r.ConfigClient).Get(ctx)
	if err != nil {
		return "", err
	}
	cm, err := openshift.NewConfigMapManager(r.KubeClient).GetCloudProviderConfig(ctx)
	if err != nil {
		return "", err
	}
	creds, err := openshift.NewSecretManager(r.KubeClient).GetVSphereCredsSecret(ctx)
	if err != nil {
		return "", err
	}
	ref := migration.Spec.TargetVCenterCredentialsSecret
	if ref.Namespace == "" {
		ref.Namespace = migration.Namespace
	}
	target, err := r.KubeClient.CoreV1().Secrets(ref.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("reading target credential revision: %w", err)
	}
	data, err := json.Marshal([]any{infra.Spec.PlatformSpec.VSphere, cm.UID, cm.ResourceVersion, creds.UID, creds.ResourceVersion,
		target.UID, target.ResourceVersion, migration.Spec.FailureDomains})
	if err != nil {
		return "", fmt.Errorf("encoding preparation revision: %w", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func readPreparationCheckpoint(migration *migrationv1alpha1.VmwareCloudFoundationMigration) (preparationCheckpoint, error) {
	var checkpoint preparationCheckpoint
	raw := migration.Annotations[preparationAnnotation]
	if raw == "" {
		return checkpoint, nil
	}
	if len(raw) > 128*1024 {
		return checkpoint, fmt.Errorf("reading preparation checkpoint: annotation exceeds limit")
	}
	if err := json.Unmarshal([]byte(raw), &checkpoint); err != nil {
		return checkpoint, fmt.Errorf("reading preparation checkpoint: %w", err)
	}
	return checkpoint, nil
}

func hasMCOCheckpoint(checkpoint preparationCheckpoint) bool {
	for _, pod := range checkpoint.Pods {
		if pod.Namespace == mcoNamespace && strings.HasPrefix(pod.Name, mcoPodPrefix) && pod.UID != "" {
			return true
		}
	}
	return false
}

func (r *VmwareCloudFoundationMigrationReconciler) checkpointConsumerReload(ctx context.Context, migration *migrationv1alpha1.VmwareCloudFoundationMigration) (preparationCheckpoint, error) {
	revision, err := r.preparationRevision(ctx, migration)
	if err != nil {
		return preparationCheckpoint{}, err
	}
	checkpoint := preparationCheckpoint{Revision: revision}
	seen := make(map[types.UID]bool)
	selectors := append([]openshift.PodSelector{{Namespace: mcoNamespace}}, openshift.VSpherePodsSelectors...)
	for _, selector := range selectors {
		pods, err := r.KubeClient.CoreV1().Pods(selector.Namespace).List(ctx, metav1.ListOptions{LabelSelector: labels.Set(selector.Labels).String()})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return checkpoint, fmt.Errorf("snapshotting consumer pods: %w", err)
		}
		for _, pod := range pods.Items {
			if selector.Namespace == mcoNamespace && !strings.HasPrefix(pod.Name, mcoPodPrefix) {
				continue
			}
			if pod.UID == "" {
				return checkpoint, fmt.Errorf("snapshotting consumer pods: pod UID is missing")
			}
			if !seen[pod.UID] {
				checkpoint.Pods = append(checkpoint.Pods, preparationPod{Namespace: pod.Namespace, Name: pod.Name, UID: pod.UID})
				seen[pod.UID] = true
			}
		}
	}
	if !hasMCOCheckpoint(checkpoint) {
		return checkpoint, fmt.Errorf("snapshotting consumer pods: waiting for MCO reload evidence")
	}
	sort.Slice(checkpoint.Pods, func(i, j int) bool {
		return checkpoint.Pods[i].Namespace+"/"+checkpoint.Pods[i].Name < checkpoint.Pods[j].Namespace+"/"+checkpoint.Pods[j].Name
	})
	data, err := json.Marshal(checkpoint)
	if err != nil {
		return checkpoint, fmt.Errorf("encoding consumer checkpoint: %w", err)
	}
	if len(data) > 128*1024 {
		return checkpoint, fmt.Errorf("encoding consumer checkpoint: annotation exceeds limit")
	}
	latest := &migrationv1alpha1.VmwareCloudFoundationMigration{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: migration.Namespace, Name: migration.Name}, latest); err != nil {
		return checkpoint, err
	}
	if latest.UID != migration.UID || latest.Generation != migration.Generation {
		return checkpoint, fmt.Errorf("checkpointing consumer reload: migration identity or generation changed")
	}
	if latest.Annotations == nil {
		latest.Annotations = make(map[string]string)
	}
	latest.Annotations[preparationAnnotation] = string(data)
	if err := execution.Check(ctx); err != nil {
		return checkpoint, err
	}
	if err := r.Update(ctx, latest); err != nil {
		return checkpoint, fmt.Errorf("checkpointing consumer reload: %w", err)
	}
	migration.Annotations = latest.Annotations
	migration.ResourceVersion = latest.ResourceVersion
	return checkpoint, nil
}

// reloadCheckpointConsumers deletes only snapshotted UIDs. A retry cannot delete
// replacement pods, including static-pod mirrors which reuse the same name.
func (r *VmwareCloudFoundationMigrationReconciler) reloadCheckpointConsumers(ctx context.Context, checkpoint preparationCheckpoint) (bool, error) {
	pending := false
	for _, original := range checkpoint.Pods {
		if original.UID == "" || original.Namespace == "" || original.Name == "" {
			return false, fmt.Errorf("reloading consumers: incomplete pod checkpoint")
		}
		pod, err := r.KubeClient.CoreV1().Pods(original.Namespace).Get(ctx, original.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("observing consumer replacement: %w", err)
		}
		if pod.UID != original.UID {
			continue
		}
		if !isPreparationConsumer(pod) {
			return false, fmt.Errorf("reloading consumers: checkpoint references an unrelated pod")
		}
		pending = true
		if pod.DeletionTimestamp != nil {
			continue
		}
		if err := execution.Check(ctx); err != nil {
			return false, err
		}
		err = r.KubeClient.CoreV1().Pods(original.Namespace).Delete(ctx, original.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &original.UID}})
		if err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("reloading snapshotted consumer: %w", err)
		}
	}
	expectedMCO := 0
	for _, original := range checkpoint.Pods {
		if original.Namespace == mcoNamespace {
			expectedMCO++
		}
	}
	if expectedMCO > 0 {
		pods, err := r.KubeClient.CoreV1().Pods(mcoNamespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, fmt.Errorf("observing MCO reload readiness: %w", err)
		}
		ready := 0
		for i := range pods.Items {
			if strings.HasPrefix(pods.Items[i].Name, mcoPodPrefix) && isReadyPreparationPod(&pods.Items[i]) {
				ready++
			}
		}
		if ready < expectedMCO {
			pending = true
		}
	}
	return !pending, nil
}

func isPreparationConsumer(pod *corev1.Pod) bool {
	if pod.Namespace == mcoNamespace {
		return strings.HasPrefix(pod.Name, mcoPodPrefix)
	}
	for _, selector := range openshift.VSpherePodsSelectors {
		if pod.Namespace == selector.Namespace && labels.SelectorFromSet(selector.Labels).Matches(labels.Set(pod.Labels)) {
			return true
		}
	}
	return false
}

func isReadyPreparationPod(pod *corev1.Pod) bool {
	if pod.DeletionTimestamp != nil {
		return false
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}
