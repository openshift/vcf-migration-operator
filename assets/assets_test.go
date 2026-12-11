package assets

import (
	"testing"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestObjects(t *testing.T) {
	objects, err := Objects()
	if err != nil {
		t.Fatalf("Objects: %v", err)
	}
	if len(objects) != 2 {
		t.Fatalf("Objects: got %d resources, want policy and binding", len(objects))
	}
	var policy admissionv1.ValidatingAdmissionPolicy
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(objects[0].Object, &policy); err != nil {
		t.Fatalf("FromUnstructured policy: %v", err)
	}
	var binding admissionv1.ValidatingAdmissionPolicyBinding
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(objects[1].Object, &binding); err != nil {
		t.Fatalf("FromUnstructured binding: %v", err)
	}
	if policy.Kind != "ValidatingAdmissionPolicy" || binding.Kind != "ValidatingAdmissionPolicyBinding" ||
		binding.Spec.PolicyName != policy.Name || objects[0].GetNamespace() != "" || objects[1].GetNamespace() != "" {
		t.Fatal("Objects: expected cluster-scoped policy followed by its binding")
	}
	if len(binding.Spec.ValidationActions) != 1 || binding.Spec.ValidationActions[0] != admissionv1.Deny {
		t.Fatal("Objects: binding must enforce Deny")
	}
}
