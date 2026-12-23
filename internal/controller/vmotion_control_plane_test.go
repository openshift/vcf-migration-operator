package controller

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	mcfgv1 "github.com/openshift/api/machineconfiguration/v1"
	configfake "github.com/openshift/client-go/config/clientset/versioned/fake"
	machinefake "github.com/openshift/client-go/machine/clientset/versioned/fake"
	mcfgfake "github.com/openshift/client-go/machineconfiguration/clientset/versioned/fake"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	fakekube "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/controller/storage"
	"github.com/openshift/vcf-migration-operator/internal/openshift"
	"github.com/openshift/vcf-migration-operator/internal/storageplan"
	"github.com/openshift/vcf-migration-operator/internal/vsphere"
)

type hotControlPlaneTestBackend struct {
	submit             func(context.Context, string, string, string, vsphere.VMotionPlacement) (vsphere.VMotionSubmission, error)
	observe            func(context.Context, string, string) (vsphere.VMotionTaskObservation, error)
	inspect            func(context.Context, string, string, string) (vsphere.VMotionVM, error)
	checkRelocate      func(context.Context, string, string, string, vsphere.VMotionPlacement) (vsphere.VMotionCheckResult, error)
	checkColdReadiness func(context.Context, string, string, string, vsphere.VMotionPlacement) error
	shutdownGuest      func(context.Context, string, string, string) (vsphere.VMotionSubmission, error)
	powerOn            func(context.Context, string, string, string) (vsphere.VMotionSubmission, error)
	list               func(context.Context, string, string, []vsphere.VMotionSourceFailureDomain, []string) (vsphere.VMotionInventory, error)
}

func (b *hotControlPlaneTestBackend) Relocate(ctx context.Context, vc, dc, biosUUID string, target vsphere.VMotionPlacement) (vsphere.VMotionSubmission, error) {
	return b.submit(ctx, vc, dc, biosUUID, target)
}
func (b *hotControlPlaneTestBackend) ShutdownGuest(ctx context.Context, vc, dc, id string) (vsphere.VMotionSubmission, error) {
	if b.shutdownGuest != nil {
		return b.shutdownGuest(ctx, vc, dc, id)
	}
	return vsphere.VMotionSubmission{}, nil
}
func (b *hotControlPlaneTestBackend) PowerOn(ctx context.Context, vc, dc, id string) (vsphere.VMotionSubmission, error) {
	if b.powerOn != nil {
		return b.powerOn(ctx, vc, dc, id)
	}
	return vsphere.VMotionSubmission{}, nil
}
func (b *hotControlPlaneTestBackend) ObserveTask(ctx context.Context, vc, id string) (vsphere.VMotionTaskObservation, error) {
	if b.observe != nil {
		return b.observe(ctx, vc, id)
	}
	return vsphere.VMotionTaskObservation{}, nil
}
func (b *hotControlPlaneTestBackend) InspectVM(ctx context.Context, vc, dc, id string) (vsphere.VMotionVM, error) {
	return b.inspect(ctx, vc, dc, id)
}
func (b *hotControlPlaneTestBackend) CheckRelocate(ctx context.Context, vc, dc, id string, target vsphere.VMotionPlacement) (vsphere.VMotionCheckResult, error) {
	if b.checkRelocate != nil {
		return b.checkRelocate(ctx, vc, dc, id, target)
	}
	return vsphere.VMotionCheckResult{}, nil
}
func (b *hotControlPlaneTestBackend) CheckColdReadiness(ctx context.Context, vc, dc, id string, target vsphere.VMotionPlacement) error {
	if b.checkColdReadiness != nil {
		return b.checkColdReadiness(ctx, vc, dc, id, target)
	}
	return nil
}
func (b *hotControlPlaneTestBackend) ListVMotionVMInventory(ctx context.Context, vc, dc string, fds []vsphere.VMotionSourceFailureDomain, ids []string) (vsphere.VMotionInventory, error) {
	return b.list(ctx, vc, dc, fds, ids)
}

type noopStorageController struct{}

func (noopStorageController) EnsureStoragePlanned(context.Context, *migrationv1alpha1.VmwareCloudFoundationMigration) (ctrl.Result, error) {
	return ctrl.Result{}, nil
}
func (noopStorageController) DeleteStaleStoragePlans(context.Context, *migrationv1alpha1.VmwareCloudFoundationMigration, *storageplan.Plan) error {
	return nil
}
func (noopStorageController) BlockUnsupportedStorageMigration(*migrationv1alpha1.VmwareCloudFoundationMigration) bool {
	return false
}
func (noopStorageController) ShouldRefreshPlan(*migrationv1alpha1.VmwareCloudFoundationMigration) bool {
	return false
}
func (noopStorageController) CheckStorageManagement(context.Context, bool) (string, error) {
	return "", nil
}
func (noopStorageController) SetupWatches(b *builder.Builder) *builder.Builder { return b }

var _ storage.Controller = noopStorageController{}

func TestNextHotControlPlaneRequiresAllWorkersSucceeded(t *testing.T) {
	s := &migrationv1alpha1.NodeMigrationStatus{
		Workers: &migrationv1alpha1.RoleMigrationStatus{Nodes: []migrationv1alpha1.NodeMigrationProgress{
			{Name: "worker-a", RequestedMode: migrationv1alpha1.VMotionModeHot, State: migrationv1alpha1.NodeMigrationStatePending},
		}},
		ControlPlane: &migrationv1alpha1.RoleMigrationStatus{Nodes: []migrationv1alpha1.NodeMigrationProgress{
			{Name: "cp-b", RequestedMode: migrationv1alpha1.VMotionModeHot, State: migrationv1alpha1.NodeMigrationStatePending},
			{Name: "cp-a", RequestedMode: migrationv1alpha1.VMotionModeHot, State: migrationv1alpha1.NodeMigrationStatePending},
		}},
	}
	if _, err := nextHotControlPlane(s); err == nil {
		t.Fatal("nextHotControlPlane allowed control plane before workers completed")
	}

	s.Workers.Nodes[0].State = migrationv1alpha1.NodeMigrationStateSucceeded
	n, err := nextHotControlPlane(s)
	if err != nil || n == nil || n.Name != "cp-a" {
		t.Fatalf("nextHotControlPlane = %+v, %v, want cp-a", n, err)
	}

	s.ControlPlane.Nodes[0].State = migrationv1alpha1.NodeMigrationStateMigrating
	n, err = nextHotControlPlane(s)
	if err != nil || n == nil || n.Name != "cp-b" {
		t.Fatalf("nextHotControlPlane active = %+v, %v, want cp-b", n, err)
	}

	s.ControlPlane.Nodes[1].State = migrationv1alpha1.NodeMigrationStatePreparing
	if _, err := nextHotControlPlane(s); err == nil {
		t.Fatal("nextHotControlPlane allowed two active control-plane nodes")
	}

	s.ControlPlane.Nodes[0].State = migrationv1alpha1.NodeMigrationStateSucceeded
	s.ControlPlane.Nodes[1].State = migrationv1alpha1.NodeMigrationStateSucceeded
	n, err = nextHotControlPlane(s)
	if err != nil || n != nil {
		t.Fatalf("nextHotControlPlane complete = %+v, %v, want nil, nil", n, err)
	}
}

const hotCPTestTargetResourcePool = "/TargetDC/host/TargetCluster/Resources"

func newHotControlPlaneFixture(t *testing.T) (*VmwareCloudFoundationMigrationReconciler, *migrationv1alpha1.VmwareCloudFoundationMigration, *hotControlPlaneTestBackend) {
	t.Helper()
	r, m := newVMotionExecutionFixture(t, interceptor.Funcs{})
	m.Spec.NodeMigration.Workers.VMotion.Mode = migrationv1alpha1.VMotionModeHot
	m.Spec.NodeMigration.ControlPlane.VMotion.Mode = migrationv1alpha1.VMotionModeHot
	m.Status.NodeMigration.FrozenPlan.Mode = migrationv1alpha1.VMotionModeHot
	m.Status.FailureDomainMappings = []migrationv1alpha1.FailureDomainMapping{{Source: "source-fd", Destination: "target-fd"}}
	m.Status.NodeMigration.Workers.RequestedMode = migrationv1alpha1.VMotionModeHot
	m.Status.NodeMigration.Workers.Nodes[0].RequestedMode = migrationv1alpha1.VMotionModeHot
	m.Status.NodeMigration.Workers.Nodes[0].State = migrationv1alpha1.NodeMigrationStateSucceeded
	m.Status.NodeMigration.Workers.Nodes[0].OriginalSchedulingState = migrationv1alpha1.NodeMigrationSchedulingStateSchedulable
	m.Status.NodeMigration.Workers.Nodes[0].ShutdownOutcome = nil
	m.Status.NodeMigration.Workers.Succeeded = 1
	m.Status.NodeMigration.Workers.Pending = 0

	cpUUIDs := []string{
		"11111111-1111-4111-8111-111111111111",
		"22222222-2222-4222-8222-222222222222",
		"33333333-3333-4333-8333-333333333333",
	}
	cpNames := []string{"cp-0", "cp-1", "cp-2"}
	cpNodes := make([]migrationv1alpha1.NodeMigrationProgress, 0, 3)
	for i, name := range cpNames {
		cpNodes = append(cpNodes, migrationv1alpha1.NodeMigrationProgress{
			Name:                    name,
			State:                   migrationv1alpha1.NodeMigrationStatePending,
			RequestedMode:           migrationv1alpha1.VMotionModeHot,
			VMBIOSUUID:              cpUUIDs[i],
			NodeUID:                 types.UID("cp-uid-" + name),
			ProviderID:              "vsphere://" + cpUUIDs[i],
			OriginalSchedulingState: migrationv1alpha1.NodeMigrationSchedulingStateSchedulable,
			TargetFailureDomain:     "target-fd",
			TargetDatacenter:        executionTestTargetDC,
			TargetResourcePool:      hotCPTestTargetResourcePool,
			TargetDatastore:         "/TargetDC/datastore/ds",
			TargetNetwork:           "/TargetDC/network/net",
			SourceInventoryPath:     "/SourceDC/vm/" + name,
		})
	}
	m.Status.NodeMigration.ControlPlane = &migrationv1alpha1.RoleMigrationStatus{
		RequestedMode: migrationv1alpha1.VMotionModeHot,
		Total:         3,
		Pending:       3,
		Nodes:         cpNodes,
	}
	m.Spec.FailureDomains[0].Topology.ResourcePool = hotCPTestTargetResourcePool
	m.Spec.FailureDomains[0].Topology.Datastore = "/TargetDC/datastore/ds"
	m.Spec.FailureDomains[0].Topology.Networks = []string{"net"}
	m.Spec.TargetVCenterCredentialsSecret = migrationv1alpha1.SecretReference{Name: "target-creds", Namespace: "openshift-vcf-migration"}
	if err := r.Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	m = readExecution(t, r, m)
	savedStatus := migrationv1alpha1.VmwareCloudFoundationMigrationStatus{
		FailureDomainMappings: m.Status.FailureDomainMappings,
		NodeMigration:         m.Status.NodeMigration,
	}
	savedStatus.FailureDomainMappings = []migrationv1alpha1.FailureDomainMapping{{Source: "source-fd", Destination: "target-fd"}}
	savedStatus.NodeMigration = &migrationv1alpha1.NodeMigrationStatus{
		Type:            migrationv1alpha1.NodeMigrationTypeVMotion,
		ExecutionID:     executionTestID,
		MigrationUID:    m.UID,
		PlanFingerprint: "fp",
		FrozenPlan: &migrationv1alpha1.NodeMigrationFrozenPlan{
			SourceVCenter:      cleanupTestSource,
			SourceDatacenter:   vmotionPlanTestSourceDatacenter,
			DestinationVCenter: executionTestTargetVC,
			Mode:               migrationv1alpha1.VMotionModeHot,
		},
		Workers: &migrationv1alpha1.RoleMigrationStatus{
			RequestedMode: migrationv1alpha1.VMotionModeHot,
			ObservedMode:  migrationv1alpha1.VMotionModeHot,
			Total:         1,
			Succeeded:     1,
			Nodes: []migrationv1alpha1.NodeMigrationProgress{{
				Name:                    executionTestNode,
				State:                   migrationv1alpha1.NodeMigrationStateSucceeded,
				RequestedMode:           migrationv1alpha1.VMotionModeHot,
				ObservedMode:            migrationv1alpha1.VMotionModeHot,
				VMBIOSUUID:              executionTestBIOSUUID,
				NodeUID:                 "node-uid",
				ProviderID:              "vsphere://" + executionTestBIOSUUID,
				OriginalSchedulingState: migrationv1alpha1.NodeMigrationSchedulingStateSchedulable,
				TargetFailureDomain:     "target-fd",
				TargetDatacenter:        executionTestTargetDC,
				TargetResourcePool:      hotCPTestTargetResourcePool,
				TargetDatastore:         "/TargetDC/datastore/ds",
				TargetNetwork:           "/TargetDC/network/net",
				SourceInventoryPath:     "/SourceDC/vm/" + executionTestNode,
			}},
		},
		ControlPlane: &migrationv1alpha1.RoleMigrationStatus{
			RequestedMode: migrationv1alpha1.VMotionModeHot,
			Total:         3,
			Pending:       3,
			Nodes:         cpNodes,
		},
	}

	infra := newInfrastructureForReadyTest([]string{cleanupTestSource, executionTestTargetVC})
	infra.Spec.PlatformSpec.VSphere.VCenters[0].Datacenters = []string{vmotionPlanTestSourceDatacenter}
	infra.Spec.PlatformSpec.VSphere.VCenters[1].Datacenters = []string{executionTestTargetDC}
	infra.Spec.PlatformSpec.VSphere.FailureDomains = []configv1.VSpherePlatformFailureDomainSpec{
		{
			Name: "source-fd", Server: cleanupTestSource, Region: "source-region", Zone: "source-zone",
			Topology: configv1.VSpherePlatformTopology{Datacenter: vmotionPlanTestSourceDatacenter, ComputeCluster: "/SourceDC/host/SourceCluster", ResourcePool: "/SourceDC/host/SourceCluster/Resources"},
		},
		m.Spec.FailureDomains[0],
	}

	featureGate := &configv1.FeatureGate{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Status: configv1.FeatureGateStatus{
			FeatureGates: []configv1.FeatureGateDetails{{
				Version: "4.18.0",
				Enabled: []configv1.FeatureGateAttributes{{Name: "VSphereMultiVCenterDay2"}},
			}},
		},
	}
	cv := &configv1.ClusterVersion{
		ObjectMeta: metav1.ObjectMeta{Name: "version"},
		Status:     configv1.ClusterVersionStatus{Desired: configv1.Release{Version: "4.18.0"}},
	}
	healthyCO := func(name string) *configv1.ClusterOperator {
		return &configv1.ClusterOperator{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Status: configv1.ClusterOperatorStatus{Conditions: []configv1.ClusterOperatorStatusCondition{
				{Type: configv1.OperatorAvailable, Status: configv1.ConditionTrue},
				{Type: configv1.OperatorProgressing, Status: configv1.ConditionFalse},
				{Type: configv1.OperatorDegraded, Status: configv1.ConditionFalse},
			}},
		}
	}
	r.ConfigClient = configfake.NewClientset(
		infra, featureGate, cv,
		healthyCO("etcd"),
		healthyCO("kube-apiserver"),
		healthyCO("kube-controller-manager"),
		healthyCO("kube-scheduler"),
		healthyCO("machine-config"),
	)
	r.MachineClient = machinefake.NewClientset()
	r.MachineConfigClient = mcfgfake.NewClientset(
		&mcfgv1.MachineConfigPool{
			ObjectMeta: metav1.ObjectMeta{Name: "master"},
			Status: mcfgv1.MachineConfigPoolStatus{
				MachineCount: 3, ReadyMachineCount: 3, UpdatedMachineCount: 3,
				Conditions: []mcfgv1.MachineConfigPoolCondition{{Type: mcfgv1.MachineConfigPoolUpdated, Status: corev1.ConditionTrue}},
			},
		},
		&mcfgv1.MachineConfigPool{
			ObjectMeta: metav1.ObjectMeta{Name: "worker"},
			Status: mcfgv1.MachineConfigPoolStatus{
				MachineCount: 1, ReadyMachineCount: 1, UpdatedMachineCount: 1,
				Conditions: []mcfgv1.MachineConfigPoolCondition{{Type: mcfgv1.MachineConfigPoolUpdated, Status: corev1.ConditionTrue}},
			},
		},
	)
	dynScheme := runtime.NewScheme()
	r.DynamicClient = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(dynScheme, preflightListKinds())
	r.StorageController = noopStorageController{}
	r.Recorder = events.NewFakeRecorder(20)
	r.OperatorNamespace = "operator-ns"
	r.OperatorDeploymentName = "operator-deployment"

	readyPod := func(ns, name, nodeName string, labels map[string]string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: types.UID("pod-" + ns + "-" + name), Labels: labels},
			Spec:       corev1.PodSpec{NodeName: nodeName},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
		}
	}
	isController := true
	opPod := func(name, nodeName string) *corev1.Pod {
		p := readyPod("operator-ns", name, nodeName, map[string]string{"control-plane": "controller-manager"})
		p.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "operator-rs", UID: "op-rs-uid", Controller: &isController}}
		return p
	}
	kubeObjs := make([]runtime.Object, 0, 14+3*len(cpNames))
	kubeObjs = append(kubeObjs,
		&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: executionTestNode, UID: "node-uid", Labels: map[string]string{"node-role.kubernetes.io/worker": ""}},
			Spec:       corev1.NodeSpec{ProviderID: "vsphere://" + executionTestBIOSUUID},
			Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: openshift.VSphereCredsSecretNamespace, Name: openshift.VSphereCredsSecretName, UID: "creds-uid", ResourceVersion: "1"},
			Data: map[string][]byte{
				cleanupTestSource + ".username":     []byte("u"),
				cleanupTestSource + ".password":     []byte("p"),
				executionTestTargetVC + ".username": []byte("tu"),
				executionTestTargetVC + ".password": []byte("tp"),
			},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: "openshift-vcf-migration", Name: "target-creds", UID: "target-creds-uid", ResourceVersion: "1"},
			Data: map[string][]byte{
				executionTestTargetVC + ".username": []byte("tu"),
				executionTestTargetVC + ".password": []byte("tp"),
			},
		},
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: openshift.CloudProviderConfigMapNamespace, Name: openshift.CloudProviderConfigMapName, UID: "cm-uid", ResourceVersion: "1"},
			Data:       map[string]string{"config": "[VirtualCenter \"" + cleanupTestSource + "\"]\n[VirtualCenter \"" + executionTestTargetVC + "\"]\n"},
		},
		readyPod("openshift-cloud-controller-manager", "ccm-0", executionTestNode, map[string]string{"k8s-app": "vsphere-cloud-controller-manager"}),
		readyPod("openshift-cloud-controller-manager-operator", "ccmo-0", executionTestNode, map[string]string{"name": "cluster-cloud-controller-manager-operator"}),
		readyPod("openshift-kube-controller-manager", "kcm-0", "cp-1", map[string]string{"app": "kube-controller-manager"}),
		readyPod(mcoNamespace, mcoPodPrefix+"new", executionTestNode, map[string]string{"k8s-app": "machine-config-operator"}),
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: "operator-ns", Name: "operator-deployment", UID: "op-deploy-uid"},
			Spec: appsv1.DeploymentSpec{
				Replicas: ptrInt32(2),
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"control-plane": "controller-manager"}},
			},
		},
		&appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "operator-ns", Name: "operator-rs", UID: "op-rs-uid",
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: "operator-deployment", UID: "op-deploy-uid", Controller: &isController}},
			},
		},
		&policyv1.PodDisruptionBudget{
			ObjectMeta: metav1.ObjectMeta{Namespace: "operator-ns", Name: "operator-deployment-availability", Generation: 1},
			Spec: policyv1.PodDisruptionBudgetSpec{
				MinAvailable: ptrIntOrString(1),
				Selector:     &metav1.LabelSelector{MatchLabels: map[string]string{"control-plane": "controller-manager"}},
			},
			Status: policyv1.PodDisruptionBudgetStatus{ObservedGeneration: 1, DisruptionsAllowed: 1},
		},
		opPod("operator-0", executionTestNode),
		opPod("operator-1", "cp-2"),
	)
	etcdPod := func(name, nodeName string) *corev1.Pod {
		p := readyPod("openshift-etcd", name, nodeName, map[string]string{"app": "etcd", "etcd": "true"})
		p.Annotations = map[string]string{corev1.MirrorPodAnnotationKey: "mirror-hash-" + nodeName}
		return p
	}
	for i, name := range cpNames {
		holder := name
		baseline := metav1.NewMicroTime(time.Now().Add(-time.Minute))
		kubeObjs = append(kubeObjs,
			&corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("cp-uid-" + name), Labels: map[string]string{"node-role.kubernetes.io/control-plane": ""}},
				Spec:       corev1.NodeSpec{ProviderID: "vsphere://" + cpUUIDs[i]},
				Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
			},
			&coordinationv1.Lease{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "kube-node-lease", Name: name, UID: types.UID("lease-" + name),
					OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Node", Name: name, UID: types.UID("cp-uid-" + name)}},
				},
				Spec: coordinationv1.LeaseSpec{HolderIdentity: &holder, RenewTime: &baseline},
			},
			etcdPod("etcd-"+name, name),
		)
	}
	r.KubeClient = fakekube.NewSimpleClientset(kubeObjs...)

	rev, err := r.preparationRevision(context.Background(), m)
	if err != nil {
		t.Fatal(err)
	}
	rawCheckpoint, err := json.Marshal(preparationCheckpoint{
		Revision: rev,
		Pods:     []preparationPod{{Namespace: mcoNamespace, Name: mcoPodPrefix + "old", UID: "old-mco-uid"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if m.Annotations == nil {
		m.Annotations = map[string]string{}
	}
	m.Annotations[preparationAnnotation] = string(rawCheckpoint)
	if err := r.Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	m = readExecution(t, r, m)
	savedStatus.Conditions = []metav1.Condition{{
		Type:               migrationv1alpha1.ConditionMultiSiteConfigured,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: m.Generation,
		Reason:             migrationv1alpha1.ReasonCompleted,
		Message:            "configured",
	}}
	m.Status = savedStatus
	if err := r.Status().Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	m = readExecution(t, r, m)

	sourceOwner := vsphere.VMotionManagedObjectReference{VCenter: cleanupTestSource, Datacenter: vmotionPlanTestSourceDatacenter, Type: "ClusterComputeResource", Value: "src-cluster"}
	targetOwner := vsphere.VMotionManagedObjectReference{VCenter: executionTestTargetVC, Datacenter: executionTestTargetDC, Type: "ClusterComputeResource", Value: "dst-cluster"}
	vmByUUID := map[string]string{
		strings.ToLower(m.Status.NodeMigration.Workers.Nodes[0].VMBIOSUUID): m.Status.NodeMigration.Workers.Nodes[0].Name,
		cpUUIDs[0]: "cp-0",
		cpUUIDs[1]: "cp-1",
		cpUUIDs[2]: "cp-2",
	}
	backend := &hotControlPlaneTestBackend{
		submit: func(context.Context, string, string, string, vsphere.VMotionPlacement) (vsphere.VMotionSubmission, error) {
			return acknowledgedRelocation()
		},
		inspect: func(_ context.Context, server, dc, uuid string) (vsphere.VMotionVM, error) {
			name := vmByUUID[strings.ToLower(uuid)]
			if sameVMotionVCenter(server, executionTestTargetVC) {
				return vsphere.VMotionVM{
					BIOSUUID: uuid, InventoryPath: "/TargetDC/vm/" + name, PowerState: "poweredOn", Host: "/TargetDC/host/TargetCluster/host",
					ResourcePoolPath:       hotCPTestTargetResourcePool,
					ResourcePoolRef:        vsphere.VMotionManagedObjectReference{VCenter: executionTestTargetVC, Datacenter: executionTestTargetDC, Type: "ResourcePool", Value: "dst-pool"},
					ResourcePoolOwner:      targetOwner,
					HostComputeResourceRef: targetOwner,
					DatastorePaths:         []string{"/TargetDC/datastore/ds"},
					NetworkPaths:           []string{"/TargetDC/network/net"},
				}, nil
			}
			return vsphere.VMotionVM{
				BIOSUUID: uuid, InventoryPath: "/SourceDC/vm/" + name, PowerState: "poweredOn", Host: "/SourceDC/host/SourceCluster/host",
				ResourcePoolPath:  "/SourceDC/host/SourceCluster/Resources",
				ResourcePoolRef:   vsphere.VMotionManagedObjectReference{VCenter: cleanupTestSource, Datacenter: vmotionPlanTestSourceDatacenter, Type: "ResourcePool", Value: "src-pool"},
				ResourcePoolOwner: sourceOwner, HostComputeResourceRef: sourceOwner,
				DatastorePaths: []string{"/SourceDC/datastore/ds"}, NetworkPaths: []string{"/SourceDC/network/net"},
			}, nil
		},
		list: func(_ context.Context, server, dc string, _ []vsphere.VMotionSourceFailureDomain, ids []string) (vsphere.VMotionInventory, error) {
			vms := make([]vsphere.VMotionVM, 0, len(ids))
			for _, id := range ids {
				name := vmByUUID[strings.ToLower(id)]
				vms = append(vms, vsphere.VMotionVM{
					BIOSUUID: id, InventoryPath: "/SourceDC/vm/" + name, PowerState: "poweredOn",
					ResourcePoolRef:   vsphere.VMotionManagedObjectReference{VCenter: server, Datacenter: dc, Type: "ResourcePool", Value: "src-pool"},
					ResourcePoolOwner: sourceOwner, NetworkAdapterCount: 1,
				})
			}
			return vsphere.VMotionInventory{
				VMs:                           vms,
				SourceFailureDomainReferences: map[string]vsphere.VMotionManagedObjectReference{"source-fd": sourceOwner},
			}, nil
		},
	}
	return r, m, backend
}

func ptrInt32(v int32) *int32                  { return &v }
func ptrIntOrString(v int) *intstr.IntOrString { x := intstr.FromInt(v); return &x }

func TestHotControlPlaneRequiresAllThreeEtcdPodsReady(t *testing.T) {
	r, m, backend := newHotControlPlaneFixture(t)
	pod, err := r.KubeClient.CoreV1().Pods("openshift-etcd").Get(context.Background(), "etcd-cp-2", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
	if _, err := r.KubeClient.CoreV1().Pods("openshift-etcd").Update(context.Background(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	_, err = r.reconcileHotControlPlane(context.Background(), m, backend, r.OperatorNamespace, r.OperatorDeploymentName)
	if err == nil || !strings.Contains(err.Error(), "etcd") {
		t.Fatalf("reconcileHotControlPlane with degraded etcd pod error = %v, want etcd health block", err)
	}
}

func TestHotControlPlaneRelocatesAndRecoversNode(t *testing.T) {
	r, m, backend := newHotControlPlaneFixture(t)
	// Pass 1: Pending -> Preparing.
	if _, err := r.reconcileHotControlPlane(context.Background(), m, backend, r.OperatorNamespace, r.OperatorDeploymentName); err != nil {
		t.Fatalf("pass 1: %v", err)
	}
	m = readExecution(t, r, m)
	if m.Status.NodeMigration.ControlPlane.Nodes[0].State != migrationv1alpha1.NodeMigrationStatePreparing {
		t.Fatalf("cp-0 state = %q, want Preparing", m.Status.NodeMigration.ControlPlane.Nodes[0].State)
	}

	// Pass 2: Cordon -> Drain -> Admit -> Submit RelocateVM -> Migrating.
	if _, err := r.reconcileHotControlPlane(context.Background(), m, backend, r.OperatorNamespace, r.OperatorDeploymentName); err != nil {
		t.Fatalf("pass 2: %v", err)
	}
	m = readExecution(t, r, m)
	if m.Status.NodeMigration.ControlPlane.Nodes[0].State != migrationv1alpha1.NodeMigrationStateMigrating || m.Status.NodeMigration.ActiveAction == nil || m.Status.NodeMigration.ActiveAction.NodeName != "cp-0" {
		t.Fatalf("after submit: node=%+v action=%+v", m.Status.NodeMigration.ControlPlane.Nodes[0], m.Status.NodeMigration.ActiveAction)
	}

	// Simulate task completion and verify reconcileVMotionAction hands off control-plane success.
	m.Status.NodeMigration.ActiveAction.ObservationState = migrationv1alpha1.NodeMigrationObservationSucceeded
	recordVMotionOutcome(m.Status.NodeMigration, metav1.Now())
	if err := r.Status().Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	m = readExecution(t, r, m)
	r.VMotionBackend = backend
	stop, _, err := r.reconcileVMotionAction(context.Background(), m)
	if err != nil || stop {
		t.Fatalf("reconcileVMotionAction did not hand off control-plane success: stop=%t err=%v", stop, err)
	}

	// Pass 3 & 4: RecoveryStartedAt, then capture Lease baseline.
	for i := range 2 {
		if _, err := r.reconcileHotControlPlane(context.Background(), m, backend, r.OperatorNamespace, r.OperatorDeploymentName); err != nil {
			t.Fatalf("recovery pass %d: %v", i, err)
		}
		m = readExecution(t, r, m)
	}
	if m.Status.NodeMigration.ControlPlane.Nodes[0].State != migrationv1alpha1.NodeMigrationStateWaitingForNode {
		t.Fatalf("cp-0 state = %q, want WaitingForNode", m.Status.NodeMigration.ControlPlane.Nodes[0].State)
	}

	// Renew Lease and complete recovery.
	lease, err := r.KubeClient.CoordinationV1().Leases("kube-node-lease").Get(context.Background(), "cp-0", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	renewed := metav1.NewMicroTime(time.Now().Add(time.Second))
	lease.Spec.RenewTime = &renewed
	if _, err := r.KubeClient.CoordinationV1().Leases(lease.Namespace).Update(context.Background(), lease, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.reconcileHotControlPlane(context.Background(), m, backend, r.OperatorNamespace, r.OperatorDeploymentName); err != nil {
		t.Fatalf("final recovery pass: %v", err)
	}
	m = readExecution(t, r, m)
	if m.Status.NodeMigration.ControlPlane.Nodes[0].State != migrationv1alpha1.NodeMigrationStateSucceeded || m.Status.NodeMigration.ControlPlane.Succeeded != 1 {
		t.Fatalf("controlPlane status = %+v, want cp-0 Succeeded", m.Status.NodeMigration.ControlPlane)
	}
	node, err := r.KubeClient.CoreV1().Nodes().Get(context.Background(), "cp-0", metav1.GetOptions{})
	if err != nil || node.Spec.Unschedulable {
		t.Fatalf("cp-0 scheduling not restored: unschedulable=%t err=%v", node.Spec.Unschedulable, err)
	}
}

func TestVMotionSourceCleanupGuardsRequireAllNodesVerifiedOnDestination(t *testing.T) {
	r, m, backend := newHotControlPlaneFixture(t)
	// Control-plane nodes are still Pending -> cleanup guard must fail.
	if err := r.validateVMotionCleanupGuards(context.Background(), m, backend); err == nil || !strings.Contains(err.Error(), "not Succeeded") {
		t.Fatalf("validateVMotionCleanupGuards with pending nodes = %v, want not Succeeded error", err)
	}

	// Mark all control-plane nodes Succeeded, keep backend returning destination VM for all nodes.
	for i := range m.Status.NodeMigration.ControlPlane.Nodes {
		m.Status.NodeMigration.ControlPlane.Nodes[i].State = migrationv1alpha1.NodeMigrationStateSucceeded
	}
	m.Status.NodeMigration.ControlPlane.Succeeded = 3
	m.Status.NodeMigration.ControlPlane.Pending = 0
	backendInspect := backend.inspect
	backend.inspect = func(ctx context.Context, server, dc, uuid string) (vsphere.VMotionVM, error) {
		if strings.EqualFold(uuid, executionTestBIOSUUID) && sameVMotionVCenter(server, executionTestTargetVC) {
			targetOwner := vsphere.VMotionManagedObjectReference{VCenter: executionTestTargetVC, Datacenter: executionTestTargetDC, Type: "ClusterComputeResource", Value: "dst-cluster"}
			return vsphere.VMotionVM{
				BIOSUUID: uuid, InventoryPath: "/TargetDC/vm/" + executionTestNode, PowerState: "poweredOn", Host: "/TargetDC/host/TargetCluster/host",
				ResourcePoolPath:  "/TargetDC/host/TargetCluster/Resources",
				ResourcePoolRef:   vsphere.VMotionManagedObjectReference{VCenter: executionTestTargetVC, Datacenter: executionTestTargetDC, Type: "ResourcePool", Value: "dst-pool"},
				ResourcePoolOwner: targetOwner, HostComputeResourceRef: targetOwner,
				DatastorePaths: []string{"/TargetDC/datastore/ds"}, NetworkPaths: []string{"/TargetDC/network/net"},
			}, nil
		}
		return backendInspect(ctx, server, dc, uuid)
	}
	if err := r.validateVMotionCleanupGuards(context.Background(), m, backend); err != nil {
		t.Fatalf("validateVMotionCleanupGuards when all nodes verified on destination: %v", err)
	}

	// Returning a VM on a different datastore for one Succeeded node must block cleanup.
	matchedInspect := backend.inspect
	backend.inspect = func(ctx context.Context, server, dc, uuid string) (vsphere.VMotionVM, error) {
		vm, err := matchedInspect(ctx, server, dc, uuid)
		if err != nil {
			return vm, err
		}
		if strings.EqualFold(uuid, executionTestBIOSUUID) && sameVMotionVCenter(server, executionTestTargetVC) {
			vm.DatastorePaths = []string{"/TargetDC/datastore/other-ds"}
		}
		return vm, nil
	}
	if err := r.validateVMotionCleanupGuards(context.Background(), m, backend); err == nil || !strings.Contains(err.Error(), "placement") {
		t.Fatalf("validateVMotionCleanupGuards with datastore mismatch = %v, want placement error", err)
	}
	backend.inspect = matchedInspect

	// Adding an intervention must block cleanup.
	m.Status.NodeMigration.Intervention = &migrationv1alpha1.NodeMigrationIntervention{Reason: "needs review"}
	if err := r.validateVMotionCleanupGuards(context.Background(), m, backend); err == nil || !strings.Contains(err.Error(), "intervention") {
		t.Fatalf("validateVMotionCleanupGuards with intervention = %v, want intervention error", err)
	}
}

func TestVMotionWorkflowAdvancesToWorkloadMigratedWhenAllNodesComplete(t *testing.T) {
	r, m, backend := newHotControlPlaneFixture(t)
	r.VMotionBackend = backend
	for i := range m.Status.NodeMigration.ControlPlane.Nodes {
		m.Status.NodeMigration.ControlPlane.Nodes[i].State = migrationv1alpha1.NodeMigrationStateSucceeded
	}
	m.Status.NodeMigration.ControlPlane.Succeeded = 3
	m.Status.NodeMigration.ControlPlane.Pending = 0
	m.Status.Conditions = append(m.Status.Conditions,
		metav1.Condition{Type: migrationv1alpha1.ConditionInfrastructurePrepared, Status: metav1.ConditionTrue, ObservedGeneration: m.Generation, Reason: migrationv1alpha1.ReasonCompleted, Message: "frozen"},
		metav1.Condition{Type: migrationv1alpha1.ConditionStoragePlanned, Status: metav1.ConditionTrue, ObservedGeneration: m.Generation, Reason: migrationv1alpha1.ReasonCompleted, Message: "planned"},
		metav1.Condition{Type: migrationv1alpha1.ConditionDestinationInitialized, Status: metav1.ConditionTrue, ObservedGeneration: m.Generation, Reason: migrationv1alpha1.ReasonCompleted, Message: "init"},
	)
	if err := r.Status().Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(m)}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	got := readExecution(t, r, m)
	cond := apimeta.FindStatusCondition(got.Status.Conditions, migrationv1alpha1.ConditionWorkloadMigrated)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("WorkloadMigrated = %+v, want True", cond)
	}
}

func TestEnsureVMotionWorkloadMigratedDispatchesControlPlaneWhenInFlight(t *testing.T) {
	r, m, backend := newHotControlPlaneFixture(t)
	r.VMotionBackend = backend

	// Pass 1: all workers Succeeded, cp-0 Pending -> transitions cp-0 to Preparing.
	if _, err := r.ensureVMotionWorkloadMigrated(context.Background(), m); err != nil {
		t.Fatalf("pass 1 ensureVMotionWorkloadMigrated: %v", err)
	}
	m = readExecution(t, r, m)
	if m.Status.NodeMigration.ControlPlane.Nodes[0].State != migrationv1alpha1.NodeMigrationStatePreparing {
		t.Fatalf("cp-0 state after pass 1 = %q, want Preparing", m.Status.NodeMigration.ControlPlane.Nodes[0].State)
	}

	// Pass 2: cp-0 is Preparing (in-flight). Must dispatch control plane instead of deadlocking in nextHotWorker.
	if _, err := r.ensureVMotionWorkloadMigrated(context.Background(), m); err != nil {
		t.Fatalf("pass 2 ensureVMotionWorkloadMigrated with cp-0 Preparing: %v", err)
	}
	m = readExecution(t, r, m)
	if m.Status.NodeMigration.ControlPlane.Nodes[0].State != migrationv1alpha1.NodeMigrationStateMigrating {
		t.Fatalf("cp-0 state after pass 2 = %q, want Migrating", m.Status.NodeMigration.ControlPlane.Nodes[0].State)
	}
}

func TestHotControlPlaneRecoveryStartsAndExpiresWhenHealthFails(t *testing.T) {
	r, m, backend := newHotControlPlaneFixture(t)
	now := metav1.Now()
	m.Status.NodeMigration.ActiveAction = &migrationv1alpha1.NodeMigrationAction{
		ExecutionID:      m.Status.NodeMigration.ExecutionID,
		ActionID:         "act-cp-0",
		NodeName:         "cp-0",
		NodeUID:          m.Status.NodeMigration.ControlPlane.Nodes[0].NodeUID,
		VMBIOSUUID:       m.Status.NodeMigration.ControlPlane.Nodes[0].VMBIOSUUID,
		OwnerVCenter:     m.Status.NodeMigration.FrozenPlan.SourceVCenter,
		Kind:             migrationv1alpha1.NodeMigrationActionRelocateVM,
		ObservationState: migrationv1alpha1.NodeMigrationObservationSucceeded,
	}
	m.Status.NodeMigration.ControlPlane.Nodes[0].State = migrationv1alpha1.NodeMigrationStateMigrating
	m.Status.NodeMigration.ControlPlane.Nodes[0].RelocationOutcome = &migrationv1alpha1.NodeMigrationOperationOutcome{
		ActionID:    "act-cp-0",
		Kind:        migrationv1alpha1.NodeMigrationActionRelocateVM,
		State:       migrationv1alpha1.NodeMigrationOutcomeSucceeded,
		CompletedAt: &now,
	}
	if err := r.Status().Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	m = readExecution(t, r, m)

	// Break etcd health on cp-2 before recovery begins.
	pod, err := r.KubeClient.CoreV1().Pods("openshift-etcd").Get(context.Background(), "etcd-cp-2", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
	if _, err := r.KubeClient.CoreV1().Pods("openshift-etcd").Update(context.Background(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	// Pass 1: must establish RecoveryStartedAt despite unhealthy etcd.
	if _, err := r.reconcileHotControlPlane(context.Background(), m, backend, r.OperatorNamespace, r.OperatorDeploymentName); err != nil {
		t.Fatalf("pass 1 recover with unhealthy etcd: %v", err)
	}
	m = readExecution(t, r, m)
	if m.Status.NodeMigration.ControlPlane.Nodes[0].RecoveryStartedAt == nil {
		t.Fatal("RecoveryStartedAt was not set when control-plane health failed")
	}

	// Advance deadline past vmotionActionTimeout: must expire into Intervention despite unhealthy etcd.
	past := metav1.NewMicroTime(time.Now().Add(-vmotionActionTimeout - time.Second))
	m.Status.NodeMigration.ControlPlane.Nodes[0].RecoveryStartedAt = &past
	if err := r.Status().Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	m = readExecution(t, r, m)
	if _, err := r.reconcileHotControlPlane(context.Background(), m, backend, r.OperatorNamespace, r.OperatorDeploymentName); err != nil {
		t.Fatalf("pass 2 expire with unhealthy etcd: %v", err)
	}
	m = readExecution(t, r, m)
	if m.Status.NodeMigration.Intervention == nil {
		t.Fatal("control-plane recovery did not expire into Intervention when health stayed degraded")
	}
}

func TestCheckControlPlaneHealthIgnoresNonMirrorEtcdPods(t *testing.T) {
	r, m, _ := newHotControlPlaneFixture(t)
	pod, err := r.KubeClient.CoreV1().Pods("openshift-etcd").Get(context.Background(), "etcd-cp-2", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	delete(pod.Annotations, corev1.MirrorPodAnnotationKey)
	if _, err := r.KubeClient.CoreV1().Pods("openshift-etcd").Update(context.Background(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := r.checkControlPlaneHealth(context.Background(), m); err == nil || !strings.Contains(err.Error(), "etcd") {
		t.Fatalf("checkControlPlaneHealth with non-mirror etcd pod = %v, want etcd health error", err)
	}
}

func TestVMotionSourceLookupErrorsPropagateInsteadOfFallingBack(t *testing.T) {
	r, m, _ := newHotControlPlaneFixture(t)
	// Point Infrastructure at a different datacenter for the same source server (validation error, not absent).
	infra, err := openshift.NewInfrastructureManager(r.ConfigClient).Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	infra.Spec.PlatformSpec.VSphere.VCenters[0].Datacenters = []string{"WrongDC"}
	if _, err := r.ConfigClient.ConfigV1().Infrastructures().Update(context.Background(), infra, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	if _, err := r.resolveVMotionSessionParams(context.Background(), m, cleanupTestSource, ""); err == nil || !strings.Contains(err.Error(), "datacenter changed") {
		t.Fatalf("resolveVMotionSessionParams with drifted source DC = %v, want datacenter changed error", err)
	}

	m.Status.SourceVCenter = ""
	if _, err := r.runVMotionPipeline(context.Background(), m, *m.Status.DeepCopy(), migrationv1alpha1.MigrationStateRunning); err == nil || !strings.Contains(err.Error(), "datacenter changed") {
		t.Fatalf("runVMotionPipeline with drifted source DC = %v, want datacenter changed error", err)
	}
}

func TestHotAdmissionTransientWaitsReportRetryingReason(t *testing.T) {
	setupRunningPipeline := func(t *testing.T) (*VmwareCloudFoundationMigrationReconciler, *migrationv1alpha1.VmwareCloudFoundationMigration) {
		t.Helper()
		r, m, backend := newHotControlPlaneFixture(t)
		r.VMotionBackend = backend
		m.Status.Conditions = append(m.Status.Conditions,
			metav1.Condition{Type: migrationv1alpha1.ConditionInfrastructurePrepared, Status: metav1.ConditionTrue, ObservedGeneration: m.Generation, Reason: migrationv1alpha1.ReasonCompleted, Message: "frozen"},
			metav1.Condition{Type: migrationv1alpha1.ConditionStoragePlanned, Status: metav1.ConditionTrue, ObservedGeneration: m.Generation, Reason: migrationv1alpha1.ReasonCompleted, Message: "planned"},
			metav1.Condition{Type: migrationv1alpha1.ConditionDestinationInitialized, Status: metav1.ConditionTrue, ObservedGeneration: m.Generation, Reason: migrationv1alpha1.ReasonCompleted, Message: "init"},
		)
		if err := r.Status().Update(context.Background(), m); err != nil {
			t.Fatal(err)
		}
		return r, readExecution(t, r, m)
	}

	cases := []struct {
		name          string
		mutate        func(t *testing.T, r *VmwareCloudFoundationMigrationReconciler)
		wantTransient bool
		wantReason    string
		wantSubstr    string
	}{
		{
			name: "progressing cluster operator is transient and includes operator name",
			mutate: func(t *testing.T, r *VmwareCloudFoundationMigrationReconciler) {
				t.Helper()
				consoleCO := &configv1.ClusterOperator{
					ObjectMeta: metav1.ObjectMeta{Name: "console"},
					Status: configv1.ClusterOperatorStatus{Conditions: []configv1.ClusterOperatorStatusCondition{
						{Type: configv1.OperatorAvailable, Status: configv1.ConditionTrue},
						{Type: configv1.OperatorProgressing, Status: configv1.ConditionTrue},
						{Type: configv1.OperatorDegraded, Status: configv1.ConditionFalse},
					}},
				}
				if _, err := r.ConfigClient.ConfigV1().ClusterOperators().Create(context.Background(), consoleCO, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			},
			wantTransient: true,
			wantReason:    migrationv1alpha1.ReasonRetrying,
			wantSubstr:    "console",
		},
		{
			name: "non-converged MachineConfigPool is transient and includes pool name",
			mutate: func(t *testing.T, r *VmwareCloudFoundationMigrationReconciler) {
				t.Helper()
				workerPool, err := r.MachineConfigClient.MachineconfigurationV1().MachineConfigPools().Get(context.Background(), "worker", metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				workerPool.Status.UpdatedMachineCount = 0
				workerPool.Status.Conditions = []mcfgv1.MachineConfigPoolCondition{
					{Type: mcfgv1.MachineConfigPoolUpdated, Status: corev1.ConditionFalse},
					{Type: mcfgv1.MachineConfigPoolUpdating, Status: corev1.ConditionTrue},
				}
				if _, err := r.MachineConfigClient.MachineconfigurationV1().MachineConfigPools().UpdateStatus(context.Background(), workerPool, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			},
			wantTransient: true,
			wantReason:    migrationv1alpha1.ReasonRetrying,
			wantSubstr:    "worker",
		},
		{
			name: "node temporarily not Ready during MCO reboot is transient",
			mutate: func(t *testing.T, r *VmwareCloudFoundationMigrationReconciler) {
				t.Helper()
				node, err := r.KubeClient.CoreV1().Nodes().Get(context.Background(), "cp-0", metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}
				if _, err := r.KubeClient.CoreV1().Nodes().UpdateStatus(context.Background(), node, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			},
			wantTransient: true,
			wantReason:    migrationv1alpha1.ReasonRetrying,
			wantSubstr:    "cp-0",
		},
		{
			name: "node role drift remains permanent Failed",
			mutate: func(t *testing.T, r *VmwareCloudFoundationMigrationReconciler) {
				t.Helper()
				node, err := r.KubeClient.CoreV1().Nodes().Get(context.Background(), executionTestNode, metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				node.Labels = map[string]string{"node-role.kubernetes.io/control-plane": ""}
				if _, err := r.KubeClient.CoreV1().Nodes().Update(context.Background(), node, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			},
			wantTransient: false,
			wantReason:    migrationv1alpha1.ReasonFailed,
			wantSubstr:    "role changed",
		},
		{
			name: "unhealthy required operator is transient",
			mutate: func(t *testing.T, r *VmwareCloudFoundationMigrationReconciler) {
				t.Helper()
				co, err := r.ConfigClient.ConfigV1().ClusterOperators().Get(context.Background(), "etcd", metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				co.Status.Conditions[2].Status = configv1.ConditionTrue // Degraded=True
				if _, err := r.ConfigClient.ConfigV1().ClusterOperators().UpdateStatus(context.Background(), co, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			},
			wantTransient: true,
			wantReason:    migrationv1alpha1.ReasonRetrying,
			wantSubstr:    "etcd",
		},
		{
			name: "missing off-node replica disruption allowance is transient",
			mutate: func(t *testing.T, r *VmwareCloudFoundationMigrationReconciler) {
				t.Helper()
				// Place an operator pod on cp-0 (the next planned node) so zero PDB disruption allowance blocks eviction.
				pod, err := r.KubeClient.CoreV1().Pods("operator-ns").Get(context.Background(), "operator-0", metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				pod.Spec.NodeName = "cp-0"
				if _, err := r.KubeClient.CoreV1().Pods("operator-ns").Update(context.Background(), pod, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
				pdb, err := r.KubeClient.PolicyV1().PodDisruptionBudgets("operator-ns").Get(context.Background(), "operator-deployment-availability", metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				pdb.Status.DisruptionsAllowed = 0
				if _, err := r.KubeClient.PolicyV1().PodDisruptionBudgets("operator-ns").UpdateStatus(context.Background(), pdb, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			},
			wantTransient: true,
			wantReason:    migrationv1alpha1.ReasonRetrying,
			wantSubstr:    "disruption allowance",
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			r, m := setupRunningPipeline(t)
			tt.mutate(t, r)
			res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(m)})
			if tt.wantTransient {
				if err != nil {
					t.Fatalf("Reconcile returned error %v for transient wait, want nil with RequeueAfter", err)
				}
				if res.RequeueAfter == 0 {
					t.Fatalf("Reconcile RequeueAfter = %v, want > 0 for transient wait", res.RequeueAfter)
				}
			} else {
				if err == nil {
					t.Fatal("Reconcile succeeded, want permanent admission error")
				}
				if isTransientError(err) {
					t.Fatalf("isTransientError(%v) = true, want false", err)
				}
			}
			got := readExecution(t, r, m)
			cond := apimeta.FindStatusCondition(got.Status.Conditions, migrationv1alpha1.ConditionWorkloadMigrated)
			if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != tt.wantReason {
				t.Fatalf("WorkloadMigrated = %+v, want False/%s", cond, tt.wantReason)
			}
			if !strings.Contains(cond.Message, tt.wantSubstr) {
				t.Fatalf("WorkloadMigrated message = %q, want substring %q", cond.Message, tt.wantSubstr)
			}
		})
	}
}

func TestCheckControlPlaneHealthUnreadyEtcdPodIsTransient(t *testing.T) {
	r, m, _ := newHotControlPlaneFixture(t)
	pod, err := r.KubeClient.CoreV1().Pods("openshift-etcd").Get(context.Background(), "etcd-cp-2", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
	if _, err := r.KubeClient.CoreV1().Pods("openshift-etcd").Update(context.Background(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	err = r.checkControlPlaneHealth(context.Background(), m)
	if err == nil || !isTransientError(err) {
		t.Fatalf("checkControlPlaneHealth with unready etcd pod = %v, want transient error", err)
	}
}

func createProgressingServiceCA(t *testing.T, r *VmwareCloudFoundationMigrationReconciler) {
	t.Helper()
	co := &configv1.ClusterOperator{
		ObjectMeta: metav1.ObjectMeta{Name: "service-ca"},
		Status: configv1.ClusterOperatorStatus{Conditions: []configv1.ClusterOperatorStatusCondition{
			{Type: configv1.OperatorAvailable, Status: configv1.ConditionTrue},
			{Type: configv1.OperatorProgressing, Status: configv1.ConditionTrue},
			{Type: configv1.OperatorDegraded, Status: configv1.ConditionFalse},
		}},
	}
	if _, err := r.ConfigClient.ConfigV1().ClusterOperators().Create(context.Background(), co, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func moveExecutionTestPodsOffWorker(t *testing.T, r *VmwareCloudFoundationMigrationReconciler) {
	t.Helper()
	pods, err := r.KubeClient.CoreV1().Pods("").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Spec.NodeName == executionTestNode {
			pod.Spec.NodeName = "cp-1"
			if _, err := r.KubeClient.CoreV1().Pods(pod.Namespace).Update(context.Background(), pod, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestPreparingTransientAdmissionRetriesWithoutAborting(t *testing.T) {
	now := metav1.Now()
	cases := []struct {
		name      string
		isWorker  bool
		postDrain bool
	}{
		{name: "control plane start-of-pass", isWorker: false, postDrain: false},
		{name: "control plane post-drain", isWorker: false, postDrain: true},
		{name: "worker start-of-pass", isWorker: true, postDrain: false},
		{name: "worker post-drain", isWorker: true, postDrain: true},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			r, m, backend := newHotControlPlaneFixture(t)
			if tt.isWorker {
				m.Status.NodeMigration.Workers.Nodes[0].State = migrationv1alpha1.NodeMigrationStatePreparing
				m.Status.NodeMigration.Workers.Nodes[0].StartedAt = &now
				m.Status.NodeMigration.Workers.Succeeded = 0
				m.Status.NodeMigration.Workers.Pending = 0
			} else {
				m.Status.NodeMigration.ControlPlane.Nodes[0].State = migrationv1alpha1.NodeMigrationStatePreparing
				m.Status.NodeMigration.ControlPlane.Nodes[0].StartedAt = &now
			}
			if err := r.Status().Update(context.Background(), m); err != nil {
				t.Fatal(err)
			}
			if tt.isWorker && tt.postDrain {
				moveExecutionTestPodsOffWorker(t, r)
			}
			createProgressingServiceCA(t, r)
			m = readExecution(t, r, m)

			var err error
			switch {
			case tt.isWorker && tt.postDrain:
				_, err = r.relocateHotWorker(context.Background(), m, &m.Status.NodeMigration.Workers.Nodes[0], backend, "operator-ns", "operator-deployment")
			case tt.isWorker:
				_, err = r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment")
			case tt.postDrain:
				_, err = r.relocateHotControlPlane(context.Background(), m, &m.Status.NodeMigration.ControlPlane.Nodes[0], backend, "operator-ns", "operator-deployment")
			default:
				_, err = r.reconcileHotControlPlane(context.Background(), m, backend, "operator-ns", "operator-deployment")
			}
			if err == nil || !isTransientError(err) {
				t.Fatalf("admission call = %v, want transient error", err)
			}
			got := readExecution(t, r, m)
			state := got.Status.NodeMigration.ControlPlane.Nodes[0].State
			if tt.isWorker {
				state = got.Status.NodeMigration.Workers.Nodes[0].State
			}
			if state != migrationv1alpha1.NodeMigrationStatePreparing {
				t.Fatalf("node state = %s, want Preparing (must not abort on transient wait)", state)
			}
		})
	}

	t.Run("permanent admission failure still aborts", func(t *testing.T) {
		r, m, backend := newHotControlPlaneFixture(t)
		m.Status.NodeMigration.ControlPlane.Nodes[0].State = migrationv1alpha1.NodeMigrationStatePreparing
		if err := r.Status().Update(context.Background(), m); err != nil {
			t.Fatal(err)
		}
		m = readExecution(t, r, m)
		if _, err := r.reconcileHotControlPlane(context.Background(), m, backend, "", ""); err != nil {
			t.Fatalf("reconcileHotControlPlane permanent failure returned err %v, want nil after persisting Aborting", err)
		}
		got := readExecution(t, r, m)
		if state := got.Status.NodeMigration.ControlPlane.Nodes[0].State; state != migrationv1alpha1.NodeMigrationStateAborting {
			t.Fatalf("control-plane state = %s, want Aborting on permanent admission failure", state)
		}
	})
}

func TestPreparingTransientAdmissionAbortsAfterTimeout(t *testing.T) {
	expired := metav1.NewTime(time.Now().Add(-vmotionPreparingTimeout - time.Minute))
	cases := []struct {
		name      string
		isWorker  bool
		postDrain bool
	}{
		{name: "control plane start-of-pass", isWorker: false, postDrain: false},
		{name: "control plane post-drain", isWorker: false, postDrain: true},
		{name: "worker start-of-pass", isWorker: true, postDrain: false},
		{name: "worker post-drain", isWorker: true, postDrain: true},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			r, m, backend := newHotControlPlaneFixture(t)
			if tt.isWorker {
				m.Status.NodeMigration.Workers.Nodes[0].State = migrationv1alpha1.NodeMigrationStatePreparing
				m.Status.NodeMigration.Workers.Nodes[0].StartedAt = &expired
				m.Status.NodeMigration.Workers.Succeeded = 0
				m.Status.NodeMigration.Workers.Pending = 0
			} else {
				m.Status.NodeMigration.ControlPlane.Nodes[0].State = migrationv1alpha1.NodeMigrationStatePreparing
				m.Status.NodeMigration.ControlPlane.Nodes[0].StartedAt = &expired
			}
			if err := r.Status().Update(context.Background(), m); err != nil {
				t.Fatal(err)
			}
			if tt.isWorker && tt.postDrain {
				moveExecutionTestPodsOffWorker(t, r)
			}
			createProgressingServiceCA(t, r)
			m = readExecution(t, r, m)

			var err error
			switch {
			case tt.isWorker && tt.postDrain:
				_, err = r.relocateHotWorker(context.Background(), m, &m.Status.NodeMigration.Workers.Nodes[0], backend, "operator-ns", "operator-deployment")
			case tt.isWorker:
				_, err = r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment")
			case tt.postDrain:
				_, err = r.relocateHotControlPlane(context.Background(), m, &m.Status.NodeMigration.ControlPlane.Nodes[0], backend, "operator-ns", "operator-deployment")
			default:
				_, err = r.reconcileHotControlPlane(context.Background(), m, backend, "operator-ns", "operator-deployment")
			}
			if err != nil {
				t.Fatalf("admission call returned err %v, want nil after persisting Aborting", err)
			}
			got := readExecution(t, r, m)
			state := got.Status.NodeMigration.ControlPlane.Nodes[0].State
			if tt.isWorker {
				state = got.Status.NodeMigration.Workers.Nodes[0].State
			}
			if state != migrationv1alpha1.NodeMigrationStateAborting {
				t.Fatalf("node state = %s, want Aborting after Preparing timeout", state)
			}
		})
	}
}

func TestHotReconcileDoesNotStarveSubmissionWithSharedReadTimeout(t *testing.T) {
	cases := []struct {
		name     string
		isWorker bool
	}{
		{name: "worker", isWorker: true},
		{name: "control plane", isWorker: false},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			r, m, backend := newHotControlPlaneFixture(t)
			now := metav1.Now()
			if tt.isWorker {
				m.Status.NodeMigration.Workers.Nodes[0].State = migrationv1alpha1.NodeMigrationStatePreparing
				m.Status.NodeMigration.Workers.Nodes[0].StartedAt = &now
				m.Status.NodeMigration.Workers.Succeeded = 0
				m.Status.NodeMigration.Workers.Pending = 0
				moveExecutionTestPodsOffWorker(t, r)
			} else {
				m.Status.NodeMigration.ControlPlane.Nodes[0].State = migrationv1alpha1.NodeMigrationStatePreparing
				m.Status.NodeMigration.ControlPlane.Nodes[0].StartedAt = &now
			}
			if err := r.Status().Update(context.Background(), m); err != nil {
				t.Fatal(err)
			}
			m = readExecution(t, r, m)

			var submitDeadline time.Time
			var submitBounded bool
			backend.submit = func(ctx context.Context, _, _, _ string, _ vsphere.VMotionPlacement) (vsphere.VMotionSubmission, error) {
				submitDeadline, submitBounded = ctx.Deadline()
				return acknowledgedRelocation()
			}

			var err error
			if tt.isWorker {
				_, err = r.reconcileHotWorkers(context.Background(), m, backend, "operator-ns", "operator-deployment")
			} else {
				_, err = r.reconcileHotControlPlane(context.Background(), m, backend, "operator-ns", "operator-deployment")
			}
			if err != nil {
				t.Fatalf("reconcile returned error: %v", err)
			}
			if !submitBounded {
				t.Fatal("Relocate submission context had no deadline")
			}
			remaining := time.Until(submitDeadline)
			if remaining <= vmotionReadTimeout {
				t.Fatalf("Relocate submission context inherited %s read timeout (remaining=%s); want action deadline > %s", vmotionReadTimeout, remaining, vmotionReadTimeout)
			}
		})
	}
}

func TestRunVMotionPipelinePersistsExecutingProgress(t *testing.T) {
	r, m, backend := newHotControlPlaneFixture(t)
	r.VMotionBackend = backend
	m.Status.Conditions = nil
	m.Status.NodeMigration.Progress = vmotionPlanMessageForMode(migrationv1alpha1.VMotionModeHot)
	if err := r.Status().Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	m = readExecution(t, r, m)
	base := *m.Status.DeepCopy()

	if _, err := r.runVMotionPipeline(context.Background(), m, base, migrationv1alpha1.MigrationStateRunning); err != nil {
		t.Fatalf("runVMotionPipeline: %v", err)
	}
	got := readExecution(t, r, m)
	const want = "Executing Hot VMotion migration"
	if got.Status.NodeMigration.Progress != want {
		t.Fatalf("status.nodeMigration.progress = %q, want %q", got.Status.NodeMigration.Progress, want)
	}
}
