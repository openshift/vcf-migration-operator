// Package assets provides the static resources maintained by the operator.
package assets

import (
	"embed"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

//go:embed admission/*.yaml
var manifests embed.FS

// Objects loads the desired static resources in dependency order. Kustomize
// configuration is deliberately excluded from the objects sent to Kubernetes.
// Add future static manifests here, before any resources that depend on them.
func Objects() ([]*unstructured.Unstructured, error) {
	paths := []string{
		"admission/storage-planning-policy.yaml",
		"admission/storage-planning-binding.yaml",
	}
	objects := make([]*unstructured.Unstructured, 0, len(paths))
	for _, path := range paths {
		data, err := manifests.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading static asset %s: %w", path, err)
		}
		obj := &unstructured.Unstructured{}
		if err := yaml.UnmarshalStrict(data, &obj.Object); err != nil {
			return nil, fmt.Errorf("decoding static asset %s: %w", path, err)
		}
		if obj.GetAPIVersion() == "" || obj.GetKind() == "" || obj.GetName() == "" {
			return nil, fmt.Errorf("loading static asset %s: apiVersion, kind, and metadata.name are required", path)
		}
		objects = append(objects, obj)
	}
	return objects, nil
}
