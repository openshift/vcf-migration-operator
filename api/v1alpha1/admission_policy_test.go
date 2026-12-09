package v1alpha1

import (
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// Exercise the shipped manifests through real admission, including generation
// handling and the status subresource; a fake client does not run these rules.
var _ = Describe("Storage planning admission policy", Ordered, func() {
	var migration *VmwareCloudFoundationMigration
	var policy admissionv1.ValidatingAdmissionPolicy
	var binding admissionv1.ValidatingAdmissionPolicyBinding

	readManifest := func(path string, into any) {
		GinkgoHelper()
		data, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(yaml.UnmarshalStrict(data, into)).To(Succeed())
	}

	newMigration := func() *VmwareCloudFoundationMigration {
		GinkgoHelper()
		resource := &VmwareCloudFoundationMigration{}
		readManifest(filepath.Join("..", "..", "config", "samples", "migration_v1alpha1_vmwarecloudfoundationmigration.yaml"), resource)
		resource.Name = ""
		resource.GenerateName = "admission-"
		resource.Namespace = "default"
		resource.Spec.State = MigrationStatePlanning
		return resource
	}

	deny := func(err error) {
		GinkgoHelper()
		Expect(err).To(HaveOccurred())
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "expected admission denial: %v", err)
		Expect(err.Error()).To(ContainSubstring(policy.Name))
	}

	plan := func() {
		GinkgoHelper()
		migration.Status.Conditions = nil
		for _, conditionType := range []string{ConditionInfrastructurePrepared, ConditionStoragePlanned} {
			migration.Status.Conditions = append(migration.Status.Conditions, metav1.Condition{
				Type: conditionType, Status: metav1.ConditionTrue, Reason: ReasonCompleted,
				Message: "Planning passed", ObservedGeneration: migration.Generation, LastTransitionTime: metav1.Now(),
			})
		}
		Expect(k8sClient.Status().Update(ctx, migration)).To(Succeed())
	}

	start := func() error {
		migration.Spec.State = MigrationStateRunning
		return k8sClient.Update(ctx, migration)
	}

	// probe is an unplanned migration. Only the policy rejects starting it; CRD
	// validation rejects storage-enabled creation in Running before admission.
	var probe *VmwareCloudFoundationMigration
	startProbe := func() error {
		started := probe.DeepCopy()
		started.Spec.State = MigrationStateRunning
		return k8sClient.Update(ctx, started, client.DryRunAll)
	}

	BeforeAll(func() {
		probe = newMigration()
		Expect(k8sClient.Create(ctx, probe)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, probe))).To(Succeed(), "deleting the admission probe")
		})
		Expect(startProbe()).To(Succeed())

		readManifest(filepath.Join("..", "..", "assets", "admission", "storage-planning-policy.yaml"), &policy)
		readManifest(filepath.Join("..", "..", "assets", "admission", "storage-planning-binding.yaml"), &binding)
		Expect(k8sClient.Create(ctx, &policy)).To(Succeed())
		// Cleanup runs in reverse order. Wait for admission to stop enforcing
		// the policy after deleting it and its binding, while the probe still exists.
		DeferCleanup(func() {
			Eventually(startProbe, 15*time.Second, 100*time.Millisecond).Should(Succeed(), "waiting for admission policy removal")
		})
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &policy))).To(Succeed(), "deleting the admission policy")
		})
		Expect(k8sClient.Create(ctx, &binding)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &binding))).To(Succeed(), "deleting the admission policy binding")
		})

		// Admission configuration is observed asynchronously. Wait for actual
		// enforcement rather than assuming that a successful create activated it.
		Eventually(func() bool {
			return apierrors.IsForbidden(startProbe())
		}, 15*time.Second, 100*time.Millisecond).Should(BeTrue())
		// envtest has no kube-controller-manager to populate policy type-checking
		// status. The accepted and denied requests below exercise CEL evaluation.
	})

	BeforeEach(func() {
		migration = newMigration()
	})

	AfterEach(func() {
		if migration != nil && migration.Name != "" {
			Expect(k8sClient.Delete(ctx, migration)).To(Succeed())
		}
	})

	// CRD validation rejects this before admission; the policy remains a second layer.
	It("rejects creation in Running even with supplied successful status", func() {
		migration.Spec.State = MigrationStateRunning
		migration.Status.StartTime = &metav1.Time{Time: time.Now()}
		migration.Status.Conditions = []metav1.Condition{{
			Type: ConditionStoragePlanned, Status: metav1.ConditionTrue, Reason: ReasonCompleted,
			ObservedGeneration: 1, LastTransitionTime: metav1.Now(),
		}}
		expectInvalid(k8sClient.Create(ctx, migration, client.DryRunAll), createStateMessage)
	})

	It("defaults omitted state to Pending and permits non-storage Running creation", func() {
		migration.Spec.State = ""
		Expect(k8sClient.Create(ctx, migration)).To(Succeed())
		Expect(migration.Spec.State).To(Equal(MigrationStatePending))
		nonStorage := newMigration()
		nonStorage.Spec.MigrateStorage = false
		nonStorage.Spec.State = MigrationStateRunning
		Expect(k8sClient.Create(ctx, nonStorage, client.DryRunAll)).To(Succeed())
	})

	It("rejects an unplanned start and ignores successful status supplied with a spec update", func() {
		Expect(k8sClient.Create(ctx, migration)).To(Succeed())
		migration.Status.Conditions = []metav1.Condition{{
			Type: ConditionStoragePlanned, Status: metav1.ConditionTrue, Reason: ReasonCompleted,
			ObservedGeneration: migration.Generation, LastTransitionTime: metav1.Now(),
		}}
		deny(start())
	})

	DescribeTable("rejects incomplete or stale planning",
		func(change func(*VmwareCloudFoundationMigration)) {
			Expect(k8sClient.Create(ctx, migration)).To(Succeed())
			plan()
			change(migration)
			Expect(k8sClient.Status().Update(ctx, migration)).To(Succeed())
			deny(start())
		},
		Entry("missing storage condition", func(m *VmwareCloudFoundationMigration) {
			m.Status.Conditions = m.Status.Conditions[:1]
		}),
		Entry("false storage condition", func(m *VmwareCloudFoundationMigration) {
			m.Status.Conditions[1].Status = metav1.ConditionFalse
		}),
		Entry("unknown storage condition", func(m *VmwareCloudFoundationMigration) {
			m.Status.Conditions[1].Status = metav1.ConditionUnknown
		}),
		Entry("storage was not configured", func(m *VmwareCloudFoundationMigration) {
			m.Status.Conditions[1].Reason = ReasonNotConfigured
		}),
		Entry("stale storage condition", func(m *VmwareCloudFoundationMigration) {
			m.Status.Conditions[1].ObservedGeneration--
		}),
		Entry("missing infrastructure condition", func(m *VmwareCloudFoundationMigration) {
			m.Status.Conditions = m.Status.Conditions[1:]
		}),
		Entry("failed infrastructure checks", func(m *VmwareCloudFoundationMigration) {
			m.Status.Conditions[0].Status = metav1.ConditionFalse
		}),
		Entry("stale infrastructure condition", func(m *VmwareCloudFoundationMigration) {
			m.Status.Conditions[0].ObservedGeneration--
		}),
	)

	It("requires a new plan after a configuration edit and allows a state-only merge patch", func() {
		Expect(k8sClient.Create(ctx, migration)).To(Succeed())
		plan()
		migration.Spec.FailureDomains[0].Server = "changed.example.com"
		Expect(k8sClient.Update(ctx, migration)).To(Succeed())
		deny(start())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(migration), migration)).To(Succeed())
		plan()
		generation := migration.Generation
		Expect(k8sClient.Patch(ctx, migration,
			client.RawPatch(types.MergePatchType, []byte(`{"spec":{"state":"Running"}}`)))).To(Succeed())
		Expect(migration.Generation).To(Equal(generation + 1))
	})

	// Storage and opt-in edits are rejected by CRD validation before admission.
	rejectedBySchema := func(message string) func(error) {
		return func(err error) {
			GinkgoHelper()
			expectInvalid(err, message)
		}
	}

	DescribeTable("rejects changing configuration together with Running",
		func(change func(*VmwareCloudFoundationMigration), reject func(error)) {
			migration.Spec.Storage = &StorageMigrationSpec{DataMigrationStrategy: VolumeDataMigrationStrategyAuto}
			migration.Spec.NodeMigration = &NodeMigrationSpec{
				Workers:      RoleMigrationSpec{Type: NodeMigrationTypeRecreate},
				ControlPlane: RoleMigrationSpec{Type: NodeMigrationTypeRecreate},
			}
			Expect(k8sClient.Create(ctx, migration)).To(Succeed())
			plan()
			change(migration)
			reject(start())
		},
		Entry("destination", func(m *VmwareCloudFoundationMigration) {
			m.Spec.FailureDomains[0].Server = "other.example.com"
		}, deny),
		Entry("credentials reference", func(m *VmwareCloudFoundationMigration) {
			m.Spec.TargetVCenterCredentialsSecret.Name = "other"
		}, deny),
		Entry("node settings", func(m *VmwareCloudFoundationMigration) {
			m.Spec.NodeMigration.Workers.MaxUnavailable = 2
		}, deny),
		Entry("removing optional configuration", func(m *VmwareCloudFoundationMigration) {
			m.Spec.NodeMigration = nil
		}, deny),
		Entry("adding optional configuration", func(m *VmwareCloudFoundationMigration) {
			m.Spec.FailureDomainMappings = []FailureDomainMapping{{Source: "source-fd-1", Destination: m.Spec.FailureDomains[0].Name}}
		}, deny),
		Entry("storage strategy", func(m *VmwareCloudFoundationMigration) {
			m.Spec.Storage.DataMigrationStrategy = VolumeDataMigrationStrategyRsync
		}, rejectedBySchema(storageMessage)),
		Entry("removing storage configuration", func(m *VmwareCloudFoundationMigration) {
			m.Spec.Storage = nil
		}, rejectedBySchema(storageMessage)),
	)

	It("rejects enabling storage and starting together", func() {
		migration.Spec.MigrateStorage = false
		Expect(k8sClient.Create(ctx, migration)).To(Succeed())
		plan()
		migration.Spec.MigrateStorage = true
		expectInvalid(start(), migrateStorageMessage)
	})

	It("permits state-only server-side apply after successful planning", func() {
		Expect(k8sClient.Create(ctx, migration)).To(Succeed())
		plan()
		patch := []byte(`{"apiVersion":"migration.openshift.io/v1alpha1","kind":"VmwareCloudFoundationMigration","spec":{"state":"Running"}}`)
		Expect(k8sClient.Patch(ctx, migration, client.RawPatch(types.ApplyPatchType, patch),
			client.FieldOwner("admission-test"), client.ForceOwnership)).To(Succeed())
	})

	It("allows status and metadata writes while waiting in Running, but rejects configuration edits", func() {
		Expect(k8sClient.Create(ctx, migration)).To(Succeed())
		plan()
		Expect(start()).To(Succeed())
		migration.Status.Conditions[1].Status = metav1.ConditionFalse
		Expect(k8sClient.Status().Update(ctx, migration)).To(Succeed())
		migration.Annotations = map[string]string{"test": "metadata"}
		Expect(k8sClient.Update(ctx, migration)).To(Succeed())
		migration.Finalizers = []string{"migration.openshift.io/test"}
		Expect(k8sClient.Update(ctx, migration)).To(Succeed())
		migration.Finalizers = nil
		Expect(k8sClient.Update(ctx, migration)).To(Succeed())
		migration.Spec.FailureDomains[0].Server = "changed.example.com"
		deny(k8sClient.Update(ctx, migration))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(migration), migration)).To(Succeed())
		migration.Spec.State = MigrationStatePlanning
		Expect(k8sClient.Update(ctx, migration)).To(Succeed())
	})

	It("allows pause and resume after start despite new live blockers", func() {
		Expect(k8sClient.Create(ctx, migration)).To(Succeed())
		plan()
		Expect(start()).To(Succeed())
		migration.Status.StartTime = &metav1.Time{Time: time.Now()}
		migration.Status.Conditions[1].Status = metav1.ConditionFalse
		Expect(k8sClient.Status().Update(ctx, migration)).To(Succeed())
		migration.Spec.State = MigrationStatePaused
		Expect(k8sClient.Update(ctx, migration)).To(Succeed())
		Expect(start()).To(Succeed())
	})

	It("requires returning to Planning when paused before starting", func() {
		Expect(k8sClient.Create(ctx, migration)).To(Succeed())
		migration.Spec.State = MigrationStatePaused
		Expect(k8sClient.Update(ctx, migration)).To(Succeed())
		plan()

		err := start()
		deny(err)
		Expect(err.Error()).To(ContainSubstring("Storage migration must be planned first: set spec.state to Planning"))
	})
})
