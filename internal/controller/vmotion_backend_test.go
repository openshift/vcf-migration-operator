package controller

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	configfake "github.com/openshift/client-go/config/clientset/versioned/fake"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	fakekube "k8s.io/client-go/kubernetes/fake"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/openshift"
)

func TestResolveVMotionSessionParams(t *testing.T) {
	ctx := context.Background()
	const (
		sourceServer = "source.example.com"
		targetServer = "target.example.com"
		sourceDC     = "SourceDC"
		targetDC     = "TargetDC"
	)

	sourceSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      openshift.VSphereCredsSecretName,
			Namespace: openshift.VSphereCredsSecretNamespace,
		},
		Data: map[string][]byte{
			"Source.Example.Com.username": []byte("src-user"),
			"Source.Example.Com.password": []byte("src-pass"),
		},
	}
	targetSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "target-creds",
			Namespace: migrationv1alpha1.SingletonNamespace,
		},
		Data: map[string][]byte{
			targetServer + ".username": []byte("dst-user"),
			targetServer + ".password": []byte("dst-pass"),
		},
	}
	infra := newInfrastructureForReadyTest([]string{"Source.Example.Com"})
	infra.Spec.PlatformSpec.VSphere.VCenters[0].Datacenters = []string{sourceDC}

	migration := newVMotionPlanMigration()
	migration.Spec.TargetVCenterCredentialsSecret = migrationv1alpha1.SecretReference{
		Name:      targetSecret.Name,
		Namespace: targetSecret.Namespace,
	}
	migration.Status.NodeMigration = &migrationv1alpha1.NodeMigrationStatus{
		FrozenPlan: &migrationv1alpha1.NodeMigrationFrozenPlan{
			SourceVCenter:      sourceServer,
			SourceDatacenter:   sourceDC,
			DestinationVCenter: targetServer,
		},
	}

	r := &VmwareCloudFoundationMigrationReconciler{
		KubeClient:   fakekube.NewClientset(sourceSecret, targetSecret),
		ConfigClient: configfake.NewClientset(infra),
	}

	tests := []struct {
		name       string
		server     string
		dc         string
		wantServer string
		wantDC     string
		wantUser   string
		wantPass   string
		wantErr    string
	}{
		{
			name:       "source with explicit datacenter uses live Infrastructure spelling",
			server:     sourceServer,
			dc:         sourceDC,
			wantServer: "Source.Example.Com",
			wantDC:     sourceDC,
			wantUser:   "src-user",
			wantPass:   "src-pass",
		},
		{
			name:       "source with empty datacenter selects frozen source datacenter",
			server:     sourceServer,
			dc:         "",
			wantServer: "Source.Example.Com",
			wantDC:     sourceDC,
			wantUser:   "src-user",
			wantPass:   "src-pass",
		},
		{
			name:       "destination with explicit datacenter uses target credentials secret",
			server:     targetServer,
			dc:         targetDC,
			wantServer: targetServer,
			wantDC:     targetDC,
			wantUser:   "dst-user",
			wantPass:   "dst-pass",
		},
		{
			name:       "destination with empty datacenter selects configured destination datacenter",
			server:     targetServer,
			dc:         "",
			wantServer: targetServer,
			wantDC:     targetDC,
			wantUser:   "dst-user",
			wantPass:   "dst-pass",
		},
		{
			name:    "unknown server fails closed",
			server:  "other.example.com",
			dc:      targetDC,
			wantErr: "unknown VMotion vCenter",
		},
		{
			name:    "mismatched source datacenter fails closed",
			server:  sourceServer,
			dc:      "WrongDC",
			wantErr: "does not match frozen source datacenter",
		},
		{
			name:    "mismatched destination datacenter fails closed",
			server:  targetServer,
			dc:      "WrongDC",
			wantErr: "is not configured for destination vCenter",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := r.resolveVMotionSessionParams(ctx, migration, tt.server, tt.dc)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("resolveVMotionSessionParams error = %v, want substring %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveVMotionSessionParams: %v", err)
			}
			if got.Server != tt.wantServer || got.Datacenter != tt.wantDC || got.Username != tt.wantUser || got.Password != tt.wantPass || !got.Insecure {
				t.Fatalf("resolveVMotionSessionParams = %+v, want server=%q dc=%q user=%q insecure=true", got, tt.wantServer, tt.wantDC, tt.wantUser)
			}
		})
	}
}

func TestResolveVMotionSessionParamsFallsBackToFrozenSourceSpelling(t *testing.T) {
	ctx := context.Background()
	sourceSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      openshift.VSphereCredsSecretName,
			Namespace: openshift.VSphereCredsSecretNamespace,
		},
		Data: map[string][]byte{
			cleanupTestSource + ".username": []byte("src-user"),
			cleanupTestSource + ".password": []byte("src-pass"),
		},
	}
	// Infrastructure already has only destination (e.g., during late observation).
	infra := newInfrastructureForReadyTest([]string{"target.example.com"})
	infra.Spec.PlatformSpec.VSphere.VCenters[0].Datacenters = []string{"TargetDC"}

	migration := newVMotionPlanMigration()
	migration.Status.NodeMigration = &migrationv1alpha1.NodeMigrationStatus{
		FrozenPlan: &migrationv1alpha1.NodeMigrationFrozenPlan{
			SourceVCenter:      cleanupTestSource,
			SourceDatacenter:   "SourceDC",
			DestinationVCenter: "target.example.com",
		},
	}

	r := &VmwareCloudFoundationMigrationReconciler{
		KubeClient:   fakekube.NewClientset(sourceSecret),
		ConfigClient: configfake.NewClientset(infra),
	}

	got, err := r.resolveVMotionSessionParams(ctx, migration, cleanupTestSource, "")
	if err != nil {
		t.Fatalf("resolveVMotionSessionParams: %v", err)
	}
	if got.Server != cleanupTestSource || got.Datacenter != "SourceDC" || got.Username != "src-user" || got.Password != "src-pass" {
		t.Fatalf("resolveVMotionSessionParams = %+v, want fallback to frozen source spelling", got)
	}
}

func TestVMotionBackendsHonorOverrides(t *testing.T) {
	migration := newVMotionPlanMigration()
	injected := &executionBackend{}

	rWithFull := &VmwareCloudFoundationMigrationReconciler{
		VMotionBackend: injected,
	}
	if got := rWithFull.vmotionReadBackend(migration); got != injected {
		t.Fatalf("vmotionReadBackend did not return injected backend")
	}
	if got := rWithFull.vmotionMutationBackend(migration); got != injected {
		t.Fatalf("vmotionMutationBackend did not return injected full backend")
	}

	// Production fallback when KubeClient is configured and no test override is set.
	rProd := &VmwareCloudFoundationMigrationReconciler{
		KubeClient: fakekube.NewClientset(),
	}
	if got := rProd.vmotionReadBackend(migration); got == nil {
		t.Fatal("vmotionReadBackend returned nil for configured production reconciler")
	}
	if got := rProd.vmotionMutationBackend(migration); got == nil {
		t.Fatal("vmotionMutationBackend returned nil for configured production reconciler")
	}

	// Minimal reconciler without KubeClient or injected backend returns nil.
	rEmpty := &VmwareCloudFoundationMigrationReconciler{}
	if got := rEmpty.vmotionReadBackend(migration); got != nil {
		t.Fatalf("vmotionReadBackend = %v, want nil when KubeClient is nil", got)
	}
	if got := rEmpty.vmotionMutationBackend(migration); got != nil {
		t.Fatalf("vmotionMutationBackend = %v, want nil when KubeClient is nil", got)
	}
}

func TestManagerManifestInjectsOperatorIdentityEnv(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "manager", "manager.yaml"))
	if err != nil {
		t.Fatalf("reading config/manager/manager.yaml: %v", err)
	}
	manifest := string(data)
	for _, want := range []string{
		"POD_NAMESPACE",
		"metadata.namespace",
		"OPERATOR_DEPLOYMENT_NAME",
		"vcf-migration-operator-controller-manager",
	} {
		if !strings.Contains(manifest, want) {
			t.Errorf("config/manager/manager.yaml missing %q", want)
		}
	}
}

func TestResolveVMotionSessionParamsMultiFailureDomainDestination(t *testing.T) {
	ctx := context.Background()
	targetSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "target-creds",
			Namespace: migrationv1alpha1.SingletonNamespace,
		},
		Data: map[string][]byte{
			"target.example.com.username": []byte("dst-user"),
			"target.example.com.password": []byte("dst-pass"),
		},
	}
	migration := newVMotionPlanMigration()
	migration.Spec.TargetVCenterCredentialsSecret = migrationv1alpha1.SecretReference{
		Name:      targetSecret.Name,
		Namespace: targetSecret.Namespace,
	}
	migration.Spec.FailureDomains = append(migration.Spec.FailureDomains, configv1.VSpherePlatformFailureDomainSpec{
		Name:   "target-fd-2",
		Server: "target.example.com",
		Topology: configv1.VSpherePlatformTopology{
			Datacenter:     "TargetDC2",
			ComputeCluster: "/TargetDC2/host/TargetCluster2",
			Datastore:      "/TargetDC2/datastore/TargetDS2",
			Networks:       []string{"/TargetDC2/network/VM Network"},
		},
	})
	migration.Status.NodeMigration = &migrationv1alpha1.NodeMigrationStatus{
		FrozenPlan: &migrationv1alpha1.NodeMigrationFrozenPlan{
			SourceVCenter:      cleanupTestSource,
			SourceDatacenter:   "SourceDC",
			DestinationVCenter: "target.example.com",
		},
	}
	r := &VmwareCloudFoundationMigrationReconciler{
		KubeClient: fakekube.NewClientset(targetSecret),
	}

	got, err := r.resolveVMotionSessionParams(ctx, migration, "target.example.com", "TargetDC2")
	if err != nil {
		t.Fatalf("resolveVMotionSessionParams: %v", err)
	}
	if got.Datacenter != "TargetDC2" {
		t.Fatalf("got datacenter %q, want TargetDC2", got.Datacenter)
	}
}
