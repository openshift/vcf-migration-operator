package controller

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/controller/storage"
	"github.com/openshift/vcf-migration-operator/internal/storageplan"
	"github.com/openshift/vcf-migration-operator/internal/util"
)

var _ = Describe("Storage planning against the API server", func() {
	Context("with a storage-enabled migration in Planning", func() {
		var (
			r       *VmwareCloudFoundationMigrationReconciler
			m       *migrationv1alpha1.VmwareCloudFoundationMigration
			req     ctrl.Request
			planKey client.ObjectKey
		)

		reconcile := func() ctrl.Result {
			GinkgoHelper()
			result, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, req.NamespacedName, m)).To(Succeed())
			return result
		}

		BeforeEach(func() {
			r, m = planningFixture(GinkgoT(), func(r *VmwareCloudFoundationMigrationReconciler, _ *migrationv1alpha1.VmwareCloudFoundationMigration) {
				r.Client = k8sClient
			})
			m.UID = ""
			m.ResourceVersion = ""
			m.Generation = 0
			m.Status = migrationv1alpha1.VmwareCloudFoundationMigrationStatus{}
			Expect(k8sClient.Create(ctx, m)).To(Succeed())
			req = ctrl.Request{NamespacedName: client.ObjectKeyFromObject(m)}
			DeferCleanup(func() {
				Expect(k8sClient.Get(ctx, req.NamespacedName, m)).To(Succeed())
				Expect(k8sClient.Delete(ctx, m)).To(Succeed())
				releaseMigrationFinalizer(ctx, m)
			})

			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app"}}
			if err := k8sClient.Create(ctx, namespace); err != nil {
				Expect(apierrors.IsAlreadyExists(err)).To(BeTrue())
			}
			planKey = client.ObjectKey{Namespace: namespace.Name, Name: storage.PlanName(m)}
			DeferCleanup(func() {
				plan := &migrationv1alpha1.StorageWorkloadMigration{
					ObjectMeta: metav1.ObjectMeta{Namespace: planKey.Namespace, Name: planKey.Name},
				}
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, plan))).To(Succeed())
			})

			util.SetCondition(m, migrationv1alpha1.ConditionInfrastructurePrepared, metav1.ConditionTrue, migrationv1alpha1.ReasonCompleted, "preflight validated")
			Expect(k8sClient.Status().Update(ctx, m)).To(Succeed())
		})

		It("persists the storage plan and waits for Running without starting", func() {
			Expect(reconcile().RequeueAfter).To(Equal(storage.PlanningResync))

			Expect(m.Status.StartTime).To(BeNil())
			ready := apimeta.FindStatusCondition(m.Status.Conditions, migrationv1alpha1.ConditionReady)
			Expect(ready).NotTo(BeNil())
			Expect(ready.Reason).To(Equal(migrationv1alpha1.ReasonWaitingOnRunningAfterPlanning))
			Expect(apimeta.FindStatusCondition(m.Status.Conditions, migrationv1alpha1.ConditionDestinationInitialized)).To(BeNil())

			plan := &migrationv1alpha1.StorageWorkloadMigration{}
			Expect(k8sClient.Get(ctx, planKey, plan)).To(Succeed())
			Expect(plan.Status.Phase).To(Equal(migrationv1alpha1.StorageWorkloadMigrationPhasePlanning))
			Expect(plan.Status.Volumes).To(HaveLen(1))
		})

		It("persists a new volume blocker and clears it when the PVC is corrected", func() {
			reconcile()

			claims := r.KubeClient.CoreV1().PersistentVolumeClaims(planKey.Namespace)
			pvc, err := claims.Get(ctx, "data", metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			pvc.Annotations = map[string]string{storageplan.TargetFailureDomainAnnotation: "missing"}
			pvc, err = claims.Update(ctx, pvc, metav1.UpdateOptions{})
			Expect(err).NotTo(HaveOccurred())
			reconcile()

			planned := apimeta.FindStatusCondition(m.Status.Conditions, migrationv1alpha1.ConditionStoragePlanned)
			Expect(planned).NotTo(BeNil())
			Expect(planned.Status).To(Equal(metav1.ConditionFalse))
			plan := &migrationv1alpha1.StorageWorkloadMigration{}
			Expect(k8sClient.Get(ctx, planKey, plan)).To(Succeed())
			Expect(plan.Status.Volumes).To(HaveLen(1))
			Expect(plan.Status.Volumes[0].Blockers).NotTo(BeEmpty())
			Expect(plan.Status.Volumes[0].Blockers[0].Reason).To(Equal("TargetFailureDomainInvalid"))

			pvc.Annotations[storageplan.TargetFailureDomainAnnotation] = m.Spec.FailureDomains[0].Name
			_, err = claims.Update(ctx, pvc, metav1.UpdateOptions{})
			Expect(err).NotTo(HaveOccurred())
			reconcile()

			planned = apimeta.FindStatusCondition(m.Status.Conditions, migrationv1alpha1.ConditionStoragePlanned)
			Expect(planned).NotTo(BeNil())
			Expect(planned.Status).To(Equal(metav1.ConditionTrue))
			Expect(k8sClient.Get(ctx, planKey, plan)).To(Succeed())
			Expect(plan.Status.Volumes).To(HaveLen(1))
			Expect(plan.Status.Volumes[0].Blockers).To(BeEmpty())
		})

		Context("when entering Running after successful planning", func() {
			BeforeEach(func() {
				reconcile()
				planned := apimeta.FindStatusCondition(m.Status.Conditions, migrationv1alpha1.ConditionStoragePlanned)
				Expect(planned).NotTo(BeNil())
				Expect(planned.Status).To(Equal(metav1.ConditionTrue))

				plannedGeneration := m.Generation
				m.Spec.State = migrationv1alpha1.MigrationStateRunning
				Expect(k8sClient.Update(ctx, m)).To(Succeed())
				Expect(m.Generation).To(BeNumerically(">", plannedGeneration))
			})

			It("blocks execution when infrastructure revalidation fails", func() {
				_, err := r.Reconcile(ctx, req)
				Expect(err).To(MatchError(ContainSubstring("target credentials secret")))

				Expect(k8sClient.Get(ctx, req.NamespacedName, m)).To(Succeed())
				preflight := apimeta.FindStatusCondition(m.Status.Conditions, migrationv1alpha1.ConditionInfrastructurePrepared)
				Expect(preflight).NotTo(BeNil())
				Expect(preflight.Status).To(Equal(metav1.ConditionFalse))
				Expect(preflight.ObservedGeneration).To(Equal(m.Generation))
				Expect(m.Status.StartTime).To(BeNil())
			})

			It("blocks execution when storage revalidation finds a new blocker", func() {
				util.SetCondition(m, migrationv1alpha1.ConditionInfrastructurePrepared, metav1.ConditionTrue, migrationv1alpha1.ReasonCompleted, "revalidated")
				Expect(k8sClient.Status().Update(ctx, m)).To(Succeed())
				volumes := r.KubeClient.CoreV1().PersistentVolumes()
				pv, err := volumes.Get(ctx, "pv", metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
				pv.Spec.VolumeMode = ptr.To(corev1.PersistentVolumeBlock)
				_, err = volumes.Update(ctx, pv, metav1.UpdateOptions{})
				Expect(err).NotTo(HaveOccurred())

				reconcile()

				planned := apimeta.FindStatusCondition(m.Status.Conditions, migrationv1alpha1.ConditionStoragePlanned)
				Expect(planned).NotTo(BeNil())
				Expect(planned.Status).To(Equal(metav1.ConditionFalse))
				Expect(planned.ObservedGeneration).To(Equal(m.Generation))
				Expect(m.Status.StartTime).To(BeNil())
			})
		})
	})

	It("rejects enabling migrateStorage after the migration has started", func() {
		_, m := planningFixture(GinkgoT())
		m.UID = ""
		m.ResourceVersion = ""
		m.Generation = 0
		m.Spec.MigrateStorage = false
		m.Spec.Storage = nil
		m.Status = migrationv1alpha1.VmwareCloudFoundationMigrationStatus{}
		Expect(k8sClient.Create(ctx, m)).To(Succeed())
		DeferCleanup(func() {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(m), m)).To(Succeed())
			Expect(k8sClient.Delete(ctx, m)).To(Succeed())
			releaseMigrationFinalizer(ctx, m)
		})

		// Before the start, storage migration can be toggled freely.
		m.Spec.MigrateStorage = true
		Expect(k8sClient.Update(ctx, m)).To(Succeed())
		m.Spec.MigrateStorage = false
		Expect(k8sClient.Update(ctx, m)).To(Succeed())

		now := metav1.Now()
		m.Status.StartTime = &now
		Expect(k8sClient.Status().Update(ctx, m)).To(Succeed())

		m.Spec.MigrateStorage = true
		err := k8sClient.Update(ctx, m)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "Update error: %v", err)
		Expect(err).To(MatchError(ContainSubstring("migrateStorage can only be changed before the migration starts")))
	})
})
