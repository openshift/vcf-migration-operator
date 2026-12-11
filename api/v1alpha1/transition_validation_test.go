package v1alpha1

import (
	"reflect"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	configv1 "github.com/openshift/api/config/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CRD validation messages for the migration state and configuration transition rules.
const (
	createStateMessage    = "a migration with migrateStorage enabled must be created in Pending or Planning"
	migrateStorageMessage = "migrateStorage can only be changed before the migration starts"
	storageMessage        = "storage can only be changed before migration starts"
	startedStateMessage   = "after the migration starts, state can only change to Running or Paused"
	mappingsMessage       = "failureDomainMappings cannot be changed after the migration starts except to restore the recorded status mapping"
	configurationMessage  = "migration configuration cannot be changed after the migration starts"
)

// postStartSpecChange is one spec update applied to a started migration.
type postStartSpecChange struct {
	// field is the spec JSON path whose mutability decision this change exercises.
	field string
	name  string
	// prepare adjusts the configuration before the migration is created and started.
	prepare func(*VmwareCloudFoundationMigration)
	mutate  func(*VmwareCloudFoundationMigration)
	// rejectedWith is the expected validation message; empty means the update is allowed.
	rejectedWith string
}

const (
	testRequestID   = "11111111-1111-4111-8111-111111111111"
	testExecutionID = "22222222-2222-4222-8222-222222222222"
	testActionID    = "33333333-3333-4333-8333-333333333333"
	otherServer     = "other.example.com"
)

func testRecoveryRequest() *NodeMigrationRecoveryRequest {
	return &NodeMigrationRecoveryRequest{RequestID: testRequestID, ExecutionID: testExecutionID, ActionID: testActionID}
}

func useVMotion(m *VmwareCloudFoundationMigration) {
	m.Spec.MigrateStorage = false
	m.Spec.Storage = nil
	vmotion := RoleMigrationSpec{Type: NodeMigrationTypeVMotion, VMotion: &VMotionSpec{Mode: VMotionModeCold}}
	m.Spec.NodeMigration = &NodeMigrationSpec{Workers: vmotion, ControlPlane: *vmotion.DeepCopy()}
}

// postStartSpecChanges records the post-start mutability decision for every
// field that the CRD rules enumerate. Structs compared as a whole, such as
// failureDomains or storage, freeze new subfields automatically. A new field
// directly under spec or spec.nodeMigration stays mutable until a rule covers
// it, so TestPostStartSpecChangesCoverEverySpecField requires a decision here.
var postStartSpecChanges = []postStartSpecChange{
	{field: "state", name: "pausing", mutate: func(m *VmwareCloudFoundationMigration) {
		m.Spec.State = MigrationStatePaused
	}},
	{field: "migrateStorage", name: "disabling storage", rejectedWith: migrateStorageMessage, mutate: func(m *VmwareCloudFoundationMigration) {
		m.Spec.MigrateStorage = false
		m.Spec.Storage = nil
	}},
	{field: "targetVCenterCredentialsSecret", name: "renaming the secret", rejectedWith: configurationMessage, mutate: func(m *VmwareCloudFoundationMigration) {
		m.Spec.TargetVCenterCredentialsSecret.Name = "other-creds"
	}},
	{field: "targetVCenterCredentialsSecret", name: "adding the secret namespace", rejectedWith: configurationMessage, mutate: func(m *VmwareCloudFoundationMigration) {
		m.Spec.TargetVCenterCredentialsSecret.Namespace = "other"
	}},
	{field: "failureDomains", name: "changing the destination server", rejectedWith: configurationMessage, mutate: func(m *VmwareCloudFoundationMigration) {
		m.Spec.FailureDomains[0].Server = otherServer
	}},
	{field: "failureDomainMappings", name: "changing a mapping", rejectedWith: mappingsMessage, mutate: func(m *VmwareCloudFoundationMigration) {
		m.Spec.FailureDomainMappings[0].Source = "source-fd-2"
	}},
	{field: "failureDomainMappings", name: "removing mappings with a single destination", rejectedWith: mappingsMessage, mutate: func(m *VmwareCloudFoundationMigration) {
		m.Spec.FailureDomainMappings = nil
	}},
	{field: "failureDomainMappings", name: "reordering mappings", prepare: addSecondMappedFailureDomain,
		mutate: func(m *VmwareCloudFoundationMigration) {
			fdm := m.Spec.FailureDomainMappings
			fdm[0], fdm[1] = fdm[1], fdm[0]
		}},
	{field: "failureDomainMappings", name: "adding mappings", rejectedWith: mappingsMessage,
		prepare: func(m *VmwareCloudFoundationMigration) { m.Spec.FailureDomainMappings = nil },
		mutate: func(m *VmwareCloudFoundationMigration) {
			m.Spec.FailureDomainMappings = []FailureDomainMapping{{Source: "source-fd-1", Destination: "target-fd-1"}}
		}},
	{field: "nodeMigration", name: "removing the engine selection", rejectedWith: configurationMessage, mutate: func(m *VmwareCloudFoundationMigration) {
		m.Spec.NodeMigration = nil
	}},
	{field: "nodeMigration", name: "adding an engine selection", rejectedWith: configurationMessage,
		prepare: func(m *VmwareCloudFoundationMigration) { m.Spec.NodeMigration = nil },
		mutate: func(m *VmwareCloudFoundationMigration) {
			m.Spec.NodeMigration = &NodeMigrationSpec{
				Workers:      RoleMigrationSpec{Type: NodeMigrationTypeRecreate},
				ControlPlane: RoleMigrationSpec{Type: NodeMigrationTypeRecreate},
			}
		}},
	{field: "nodeMigration.workers", name: "changing the worker engine settings", rejectedWith: configurationMessage,
		mutate: func(m *VmwareCloudFoundationMigration) { m.Spec.NodeMigration.Workers.MaxUnavailable = 2 }},
	{field: "nodeMigration.controlPlane", name: "changing the control-plane mode", rejectedWith: configurationMessage,
		prepare: useVMotion,
		mutate: func(m *VmwareCloudFoundationMigration) {
			m.Spec.NodeMigration.ControlPlane.VMotion.Mode = VMotionModeHot
		}},
	{field: "nodeMigration.recoveryRequest", name: "adding a recovery request",
		prepare: useVMotion,
		mutate:  func(m *VmwareCloudFoundationMigration) { m.Spec.NodeMigration.RecoveryRequest = testRecoveryRequest() }},
	{field: "nodeMigration.recoveryRequest", name: "changing a recovery request",
		prepare: func(m *VmwareCloudFoundationMigration) {
			useVMotion(m)
			m.Spec.NodeMigration.RecoveryRequest = testRecoveryRequest()
		},
		mutate: func(m *VmwareCloudFoundationMigration) {
			m.Spec.NodeMigration.RecoveryRequest.ActionID = "44444444-4444-4444-8444-444444444444"
			m.Spec.NodeMigration.RecoveryRequest.Reason = "Administrator inspected the VM"
		}},
	{field: "nodeMigration.recoveryRequest", name: "removing a recovery request",
		prepare: func(m *VmwareCloudFoundationMigration) {
			useVMotion(m)
			m.Spec.NodeMigration.RecoveryRequest = testRecoveryRequest()
		},
		mutate: func(m *VmwareCloudFoundationMigration) { m.Spec.NodeMigration.RecoveryRequest = nil }},
	{field: "storage", name: "changing the strategy", rejectedWith: storageMessage, mutate: func(m *VmwareCloudFoundationMigration) {
		m.Spec.Storage.DataMigrationStrategy = VolumeDataMigrationStrategyRsync
	}},
	{field: "storage", name: "adding a class mapping", rejectedWith: storageMessage, mutate: func(m *VmwareCloudFoundationMigration) {
		m.Spec.Storage.StorageClassMapping = []StorageClassMapping{{Source: "thin", Target: "thin-csi"}}
	}},
	{field: "storage", name: "removing storage", rejectedWith: storageMessage, mutate: func(m *VmwareCloudFoundationMigration) {
		m.Spec.Storage = nil
	}},
	{field: "storage", name: "adding storage", rejectedWith: storageMessage,
		prepare: func(m *VmwareCloudFoundationMigration) { m.Spec.Storage = nil },
		mutate: func(m *VmwareCloudFoundationMigration) {
			m.Spec.Storage = &StorageMigrationSpec{DataMigrationStrategy: VolumeDataMigrationStrategyRsync}
		}},
}

// addSecondMappedFailureDomain adds a second destination failure domain and
// maps a second source failure domain to it.
func addSecondMappedFailureDomain(m *VmwareCloudFoundationMigration) {
	fd := *m.Spec.FailureDomains[0].DeepCopy()
	fd.Name, fd.Zone = "target-fd-2", "target-zone-2"
	m.Spec.FailureDomains = append(m.Spec.FailureDomains, fd)
	m.Spec.FailureDomainMappings = append(m.Spec.FailureDomainMappings,
		FailureDomainMapping{Source: "source-fd-2", Destination: fd.Name})
}

// jsonFieldPaths returns the JSON names of t's fields, prefixed with prefix.
func jsonFieldPaths(t reflect.Type, prefix string) []string {
	paths := make([]string, 0, t.NumField())
	for i := range t.NumField() {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		paths = append(paths, prefix+name)
	}
	return paths
}

func TestPostStartSpecChangesCoverEverySpecField(t *testing.T) {
	want := sets.New(jsonFieldPaths(reflect.TypeFor[VmwareCloudFoundationMigrationSpec](), "")...)
	want.Insert(jsonFieldPaths(reflect.TypeFor[NodeMigrationSpec](), "nodeMigration.")...)

	got := sets.New[string]()
	for _, change := range postStartSpecChanges {
		got.Insert(change.field)
	}
	if missing := want.Difference(got); missing.Len() > 0 {
		t.Errorf("spec fields without a post-start mutability decision: %v; add CEL coverage and a postStartSpecChanges entry", sets.List(missing))
	}
	if unknown := got.Difference(want); unknown.Len() > 0 {
		t.Errorf("postStartSpecChanges names unknown spec fields: %v", sets.List(unknown))
	}
}

// expectInvalid asserts that CRD schema validation rejected a request with message.
func expectInvalid(err error, message string) {
	GinkgoHelper()
	Expect(err).To(HaveOccurred())
	Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected a validation error: %v", err)
	Expect(err.Error()).To(ContainSubstring(message))
}

var _ = Describe("Migration transition validation", func() {
	newMigration := func() *VmwareCloudFoundationMigration {
		return &VmwareCloudFoundationMigration{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "transition-", Namespace: "default"},
			Spec: VmwareCloudFoundationMigrationSpec{
				State:                          MigrationStatePlanning,
				MigrateStorage:                 true,
				TargetVCenterCredentialsSecret: SecretReference{Name: "target-vcenter-creds"},
				FailureDomains: []configv1.VSpherePlatformFailureDomainSpec{{
					Name: "target-fd-1", Region: "target-region", Zone: "target-zone-1", Server: "vcenter-target.example.com",
					Topology: configv1.VSpherePlatformTopology{
						Datacenter: "TargetDC", ComputeCluster: "/TargetDC/host/TargetCluster",
						Datastore: "/TargetDC/datastore/TargetDS", Networks: []string{"VM Network"},
						Template: "/TargetDC/vm/rhcos-template",
					},
				}},
			},
		}
	}

	// newConfiguredMigration sets every optional configuration field.
	newConfiguredMigration := func() *VmwareCloudFoundationMigration {
		m := newMigration()
		m.Spec.FailureDomainMappings = []FailureDomainMapping{{Source: "source-fd-1", Destination: "target-fd-1"}}
		m.Spec.Storage = &StorageMigrationSpec{DataMigrationStrategy: VolumeDataMigrationStrategyAuto}
		recreate := RoleMigrationSpec{Type: NodeMigrationTypeRecreate}
		m.Spec.NodeMigration = &NodeMigrationSpec{Workers: recreate, ControlPlane: recreate}
		return m
	}

	create := func(m *VmwareCloudFoundationMigration) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, m)).To(Succeed())
		DeferCleanup(func() {
			latest := &VmwareCloudFoundationMigration{}
			key := client.ObjectKeyFromObject(m)
			err := k8sClient.Get(ctx, key, latest)
			if apierrors.IsNotFound(err) {
				return
			}
			Expect(err).To(Succeed(), "looking up migration %s for cleanup", key)
			if len(latest.Finalizers) > 0 {
				latest.Finalizers = nil
				Expect(k8sClient.Update(ctx, latest)).To(Succeed())
			}
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, latest))).To(Succeed())
		})
	}

	setState := func(m *VmwareCloudFoundationMigration, state MigrationState) {
		GinkgoHelper()
		m.Spec.State = state
		Expect(k8sClient.Update(ctx, m)).To(Succeed())
	}

	// createInState creates m in Planning, then moves it to state before start.
	createInState := func(m *VmwareCloudFoundationMigration, state MigrationState) {
		GinkgoHelper()
		m.Spec.State = MigrationStatePlanning
		create(m)
		if state != MigrationStatePlanning {
			setState(m, state)
		}
	}

	markStarted := func(m *VmwareCloudFoundationMigration) {
		GinkgoHelper()
		m.Status.StartTime = &metav1.Time{Time: time.Now()}
		Expect(k8sClient.Status().Update(ctx, m)).To(Succeed())
	}

	// createStarted creates m, starts it in Running, then moves it to state.
	// A started migration in Planning represents an object reset before these rules.
	createStarted := func(m *VmwareCloudFoundationMigration, state MigrationState) {
		GinkgoHelper()
		if state == MigrationStatePlanning {
			createInState(m, MigrationStatePlanning)
			markStarted(m)
			return
		}
		createInState(m, MigrationStateRunning)
		markStarted(m)
		if state != MigrationStateRunning {
			setState(m, state)
		}
	}

	forgeSuccessfulStatus := func(m *VmwareCloudFoundationMigration) {
		m.Status.StartTime = &metav1.Time{Time: time.Now()}
		for _, conditionType := range []string{ConditionInfrastructurePrepared, ConditionStoragePlanned} {
			m.Status.Conditions = append(m.Status.Conditions, metav1.Condition{
				Type: conditionType, Status: metav1.ConditionTrue, Reason: ReasonCompleted,
				ObservedGeneration: 1, LastTransitionTime: metav1.Now(),
			})
		}
	}

	Context("on create", func() {
		DescribeTable("requires a storage-enabled migration to start in Pending or Planning",
			func(migrateStorage bool, state MigrationState, forgeStatus, wantAllowed bool) {
				m := newMigration()
				m.Spec.MigrateStorage = migrateStorage
				m.Spec.State = state
				if forgeStatus {
					forgeSuccessfulStatus(m)
				}
				if !wantAllowed {
					expectInvalid(k8sClient.Create(ctx, m), createStateMessage)
					return
				}
				create(m)
				Expect(m.Status.StartTime).To(BeNil(), "status supplied on create must not be persisted")
			},
			Entry("storage in Pending", true, MigrationStatePending, false, true),
			Entry("storage in Planning", true, MigrationStatePlanning, false, true),
			Entry("storage in Pending ignoring forged status", true, MigrationStatePending, true, true),
			Entry("storage in Running", true, MigrationStateRunning, false, false),
			Entry("storage in Running with forged status", true, MigrationStateRunning, true, false),
			Entry("storage in Paused", true, MigrationStatePaused, false, false),
			Entry("storage in Paused with forged status", true, MigrationStatePaused, true, false),
			Entry("non-storage in Running", false, MigrationStateRunning, false, true),
			Entry("non-storage in Paused", false, MigrationStatePaused, false, true),
		)

		It("defaults an omitted state to Pending for a storage-enabled migration", func() {
			m := newMigration()
			m.Spec.State = ""
			create(m)
			Expect(m.Spec.State).To(Equal(MigrationStatePending))
		})
	})

	Context("before start", func() {
		DescribeTable("changes migrateStorage in either direction only between Pending and Planning",
			func(oldState, newState MigrationState, wantAllowed bool) {
				for _, from := range []bool{true, false} {
					By("changing migrateStorage from " + map[bool]string{true: "true", false: "false"}[from])
					m := newMigration()
					m.Spec.MigrateStorage = from
					createInState(m, oldState)
					m.Spec.State = newState
					m.Spec.MigrateStorage = !from
					err := k8sClient.Update(ctx, m)
					if wantAllowed {
						Expect(err).NotTo(HaveOccurred())
					} else {
						expectInvalid(err, migrateStorageMessage)
					}
				}
			},
			Entry("Pending to Pending", MigrationStatePending, MigrationStatePending, true),
			Entry("Planning to Planning", MigrationStatePlanning, MigrationStatePlanning, true),
			Entry("Pending to Planning", MigrationStatePending, MigrationStatePlanning, true),
			Entry("Planning to Pending", MigrationStatePlanning, MigrationStatePending, true),
			Entry("Planning to Running", MigrationStatePlanning, MigrationStateRunning, false),
			Entry("Planning to Paused", MigrationStatePlanning, MigrationStatePaused, false),
			Entry("Running to Running", MigrationStateRunning, MigrationStateRunning, false),
			Entry("Running to Planning", MigrationStateRunning, MigrationStatePlanning, false),
			Entry("Paused to Paused", MigrationStatePaused, MigrationStatePaused, false),
			Entry("Paused to Planning", MigrationStatePaused, MigrationStatePlanning, false),
		)

		It("retains migrateStorage while starting", func() {
			m := newMigration()
			createInState(m, MigrationStatePlanning)
			setState(m, MigrationStateRunning)
		})

		DescribeTable("returns an unstarted migration to Planning for a fresh plan",
			func(state MigrationState) {
				m := newConfiguredMigration()
				createInState(m, state)
				setState(m, MigrationStatePlanning)
				m.Spec.Storage.DataMigrationStrategy = VolumeDataMigrationStrategyRsync
				m.Spec.FailureDomains[0].Server = otherServer
				Expect(k8sClient.Update(ctx, m)).To(Succeed())
			},
			Entry("from Running", MigrationStateRunning),
			Entry("from Paused", MigrationStatePaused),
			Entry("from Pending", MigrationStatePending),
		)

		It("allows recovery requests before start", func() {
			m := newConfiguredMigration()
			useVMotion(m)
			createInState(m, MigrationStatePlanning)
			m.Spec.NodeMigration.RecoveryRequest = testRecoveryRequest()
			Expect(k8sClient.Update(ctx, m)).To(Succeed())
		})
	})

	Context("after start", func() {
		DescribeTable("rejects changing migrateStorage in either direction",
			func(state MigrationState) {
				for _, from := range []bool{true, false} {
					By("changing migrateStorage from " + map[bool]string{true: "true", false: "false"}[from])
					m := newMigration()
					m.Spec.MigrateStorage = from
					createStarted(m, state)
					m.Spec.MigrateStorage = !from
					expectInvalid(k8sClient.Update(ctx, m), migrateStorageMessage)
				}
			},
			Entry("in Running", MigrationStateRunning),
			Entry("in Paused", MigrationStatePaused),
			Entry("in Planning after an earlier reset", MigrationStatePlanning),
		)

		It("applies the same rules to merge patches", func() {
			m := newMigration()
			createStarted(m, MigrationStateRunning)
			expectInvalid(k8sClient.Patch(ctx, m, client.RawPatch(types.MergePatchType,
				[]byte(`{"spec":{"migrateStorage":false}}`))), migrateStorageMessage)
			expectInvalid(k8sClient.Patch(ctx, m, client.RawPatch(types.MergePatchType,
				[]byte(`{"spec":{"state":"Planning"}}`))), startedStateMessage)
			Expect(k8sClient.Patch(ctx, m, client.RawPatch(types.MergePatchType,
				[]byte(`{"spec":{"state":"Paused"}}`)))).To(Succeed())
		})

		It("evaluates the persisted start time rather than status supplied with a spec update", func() {
			unstarted := newMigration()
			createInState(unstarted, MigrationStatePlanning)
			unstarted.Status.StartTime = &metav1.Time{Time: time.Now()}
			unstarted.Spec.MigrateStorage = false
			Expect(k8sClient.Update(ctx, unstarted)).To(Succeed())
			Expect(unstarted.Status.StartTime).To(BeNil())

			started := newMigration()
			createStarted(started, MigrationStateRunning)
			started.Status.StartTime = nil
			started.Spec.MigrateStorage = false
			expectInvalid(k8sClient.Update(ctx, started), migrateStorageMessage)
		})

		DescribeTable("restricts state transitions to Running and Paused",
			func(from, to MigrationState, wantAllowed bool) {
				for _, migrateStorage := range []bool{true, false} {
					m := newMigration()
					m.Spec.MigrateStorage = migrateStorage
					createStarted(m, from)
					m.Spec.State = to
					err := k8sClient.Update(ctx, m)
					if wantAllowed {
						Expect(err).NotTo(HaveOccurred())
					} else {
						expectInvalid(err, startedStateMessage)
					}
				}
			},
			Entry("Running to Paused", MigrationStateRunning, MigrationStatePaused, true),
			Entry("Paused to Running", MigrationStatePaused, MigrationStateRunning, true),
			Entry("Running to Planning", MigrationStateRunning, MigrationStatePlanning, false),
			Entry("Running to Pending", MigrationStateRunning, MigrationStatePending, false),
			Entry("Paused to Planning", MigrationStatePaused, MigrationStatePlanning, false),
			Entry("Paused to Pending", MigrationStatePaused, MigrationStatePending, false),
			Entry("Planning after an earlier reset to Running", MigrationStatePlanning, MigrationStateRunning, true),
			Entry("Planning after an earlier reset to Pending", MigrationStatePlanning, MigrationStatePending, false),
		)

		for _, change := range postStartSpecChanges {
			It("decides "+change.field+": "+change.name, func() {
				m := newConfiguredMigration()
				if change.prepare != nil {
					change.prepare(m)
				}
				createStarted(m, MigrationStateRunning)
				change.mutate(m)
				err := k8sClient.Update(ctx, m)
				if change.rejectedWith == "" {
					Expect(err).NotTo(HaveOccurred())
				} else {
					expectInvalid(err, change.rejectedWith)
				}
			})
		}

		It("rejects removing mappings even when recorded status keeps the object valid", func() {
			m := newConfiguredMigration()
			addSecondMappedFailureDomain(m)
			createInState(m, MigrationStateRunning)
			m.Status.FailureDomainMappings = m.Spec.FailureDomainMappings
			markStarted(m)

			m.Spec.FailureDomainMappings = nil
			err := k8sClient.Update(ctx, m)
			expectInvalid(err, mappingsMessage)
			Expect(err.Error()).NotTo(ContainSubstring("failureDomainMappings is required"),
				"the recorded mapping alone must satisfy the required-mapping rule")
		})

		It("repairs a legacy mapping only to the recorded pairs without unfreezing other configuration", func() {
			m := newConfiguredMigration()
			addSecondMappedFailureDomain(m)
			recorded := []FailureDomainMapping{m.Spec.FailureDomainMappings[1], m.Spec.FailureDomainMappings[0]}
			m.Spec.FailureDomainMappings[0].Source = "legacy-drift"
			createInState(m, MigrationStateRunning)
			m.Status.FailureDomainMappings = recorded
			markStarted(m)

			wrong := m.DeepCopy()
			wrong.Spec.FailureDomainMappings[0].Source = "different-drift"
			wrong.Status.FailureDomainMappings = wrong.Spec.FailureDomainMappings
			expectInvalid(k8sClient.Update(ctx, wrong), mappingsMessage)

			combined := m.DeepCopy()
			combined.Spec.FailureDomainMappings = []FailureDomainMapping{recorded[1], recorded[0]}
			combined.Spec.TargetVCenterCredentialsSecret.Name = "other-creds"
			expectInvalid(k8sClient.Update(ctx, combined), configurationMessage)

			m.Spec.FailureDomainMappings = combined.Spec.FailureDomainMappings
			Expect(k8sClient.Update(ctx, m)).To(Succeed())
		})

		It("preserves metadata, finalizer, status, pause, resume, and deletion", func() {
			m := newConfiguredMigration()
			createStarted(m, MigrationStateRunning)

			By("publishing a live blocker from an older generation")
			m.Status.Conditions = []metav1.Condition{{
				Type: ConditionStoragePlanned, Status: metav1.ConditionFalse, Reason: ReasonPlanBlocked,
				Message: "new blocker", ObservedGeneration: m.Generation - 1, LastTransitionTime: metav1.Now(),
			}}
			Expect(k8sClient.Status().Update(ctx, m)).To(Succeed())

			By("updating labels, annotations, and finalizers")
			m.Labels = map[string]string{"test": "label"}
			m.Annotations = map[string]string{AnnotationAllowDeletion: "true"}
			m.Finalizers = []string{FinalizerName}
			Expect(k8sClient.Update(ctx, m)).To(Succeed())

			By("pausing and resuming")
			setState(m, MigrationStatePaused)
			setState(m, MigrationStateRunning)

			By("deleting and releasing the finalizer")
			Expect(k8sClient.Delete(ctx, m)).To(Succeed())
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(m), m)).To(Succeed())
			Expect(m.DeletionTimestamp).NotTo(BeNil())
			m.Finalizers = nil
			Expect(k8sClient.Update(ctx, m)).To(Succeed())
			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(m), &VmwareCloudFoundationMigration{}))
			}).Should(BeTrue())
		})

		It("keeps metadata updates working on an object started before these rules", func() {
			m := newMigration()
			createStarted(m, MigrationStatePlanning)
			m.Annotations = map[string]string{"test": "metadata"}
			Expect(k8sClient.Update(ctx, m)).To(Succeed())
		})
	})
})
