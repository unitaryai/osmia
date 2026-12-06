//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os/exec"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes/scheme"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHelmControllerNamespace(t *testing.T) {
	const namespace = "other"
	manifest, err := exec.CommandContext(t.Context(), "helm", "template", "x", "../../charts/osmia", "--namespace", namespace).Output()
	require.NoError(t, err)

	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(manifest), 4096)
	var deployment *appsv1.Deployment
	var role *rbacv1.Role
	var binding *rbacv1.RoleBinding
	for {
		var document json.RawMessage
		err := decoder.Decode(&document)
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		if len(document) == 0 {
			continue
		}
		object, _, err := scheme.Codecs.UniversalDeserializer().Decode(document, nil, nil)
		require.NoError(t, err)
		switch resource := object.(type) {
		case *appsv1.Deployment:
			deployment = resource
		case *rbacv1.Role:
			role = resource
		case *rbacv1.RoleBinding:
			binding = resource
		case *rbacv1.ClusterRole, *rbacv1.ClusterRoleBinding:
			t.Errorf("unexpected cluster-wide RBAC resource %T", resource)
		}
	}

	require.NotNil(t, deployment)
	require.NotEmpty(t, deployment.Spec.Template.Spec.Containers)
	assert.Contains(t, deployment.Spec.Template.Spec.Containers[0].Args, "--namespace="+namespace)
	require.NotNil(t, role)
	assert.Equal(t, namespace, role.Namespace)
	require.NotNil(t, binding)
	assert.Equal(t, namespace, binding.Namespace)
	assert.Equal(t, rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name}, binding.RoleRef)
	assert.Contains(t, binding.Subjects, rbacv1.Subject{
		Kind: rbacv1.ServiceAccountKind, Name: deployment.Spec.Template.Spec.ServiceAccountName, Namespace: namespace,
	})
}

// TestHelmResourcesExist verifies that all expected Kubernetes resources
// produced by the Helm chart are present in the test namespace.
func TestHelmResourcesExist(t *testing.T) {
	client := newK8sClient(t)
	ns := testNamespace()
	ctx := context.Background()

	t.Run("deployment/osmia", func(t *testing.T) {
		_, err := client.AppsV1().Deployments(ns).Get(ctx, "osmia", metav1.GetOptions{})
		require.NoError(t, err, "Deployment osmia should exist")
	})

	t.Run("service/osmia-metrics", func(t *testing.T) {
		_, err := client.CoreV1().Services(ns).Get(ctx, "osmia-metrics", metav1.GetOptions{})
		require.NoError(t, err, "Service osmia-metrics should exist")
	})

	t.Run("service/osmia-webhook", func(t *testing.T) {
		_, err := client.CoreV1().Services(ns).Get(ctx, "osmia-webhook", metav1.GetOptions{})
		require.NoError(t, err, "Service osmia-webhook should exist")
	})

	t.Run("configmap/osmia-config", func(t *testing.T) {
		_, err := client.CoreV1().ConfigMaps(ns).Get(ctx, "osmia-config", metav1.GetOptions{})
		require.NoError(t, err, "ConfigMap osmia-config should exist")
	})

	t.Run("serviceaccount/osmia", func(t *testing.T) {
		_, err := client.CoreV1().ServiceAccounts(ns).Get(ctx, "osmia", metav1.GetOptions{})
		require.NoError(t, err, "ServiceAccount osmia should exist")
	})

	t.Run("role/osmia", func(t *testing.T) {
		_, err := client.RbacV1().Roles(ns).Get(ctx, "osmia", metav1.GetOptions{})
		require.NoError(t, err, "Role osmia should exist")
	})

	t.Run("rolebinding/osmia", func(t *testing.T) {
		_, err := client.RbacV1().RoleBindings(ns).Get(ctx, "osmia", metav1.GetOptions{})
		require.NoError(t, err, "RoleBinding osmia should exist")
	})
}

// TestHelmConfigMapContent verifies that the osmia-config ConfigMap contains
// the expected engine and guardrail configuration.
func TestHelmConfigMapContent(t *testing.T) {
	client := newK8sClient(t)
	ns := testNamespace()

	cm, err := client.CoreV1().ConfigMaps(ns).Get(
		context.Background(), "osmia-config", metav1.GetOptions{},
	)
	require.NoError(t, err)

	data, ok := cm.Data["config.yaml"]
	require.True(t, ok, "ConfigMap must contain a config.yaml key")

	assert.True(t, strings.Contains(data, "claude-code"),
		"config.yaml should reference the claude-code engine")
	assert.True(t, strings.Contains(data, "guardrails"),
		"config.yaml should contain guardrail settings")
}

// TestHelmRolePermissions verifies that the Role contains the
// minimum required RBAC rules for the controller to operate.
func TestHelmRolePermissions(t *testing.T) {
	client := newK8sClient(t)

	role, err := client.RbacV1().Roles(testNamespace()).Get(
		context.Background(), "osmia", metav1.GetOptions{},
	)
	require.NoError(t, err)

	type ruleKey struct {
		apiGroup string
		resource string
	}

	// ruleIndex maps (apiGroup, resource) -> set of verbs present in the role.
	ruleIndex := make(map[ruleKey][]string)
	for _, rule := range role.Rules {
		for _, ag := range rule.APIGroups {
			for _, res := range rule.Resources {
				k := ruleKey{apiGroup: ag, resource: res}
				ruleIndex[k] = append(ruleIndex[k], rule.Verbs...)
			}
		}
	}

	tests := []struct {
		apiGroup string
		resource string
		verbs    []string
	}{
		{"batch", "jobs", []string{"create", "delete", "get", "list", "watch"}},
		{"", "pods", []string{"get", "list", "watch"}},
		{"", "secrets", []string{"get"}},
		{"coordination.k8s.io", "leases", []string{"get", "list", "watch"}},
	}

	for _, tc := range tests {
		k := ruleKey{apiGroup: tc.apiGroup, resource: tc.resource}
		presentVerbs := ruleIndex[k]
		assert.NotEmpty(t, presentVerbs,
			"Role should have a rule for %s/%s", tc.apiGroup, tc.resource)
		for _, v := range tc.verbs {
			assert.Contains(t, presentVerbs, v,
				"Role rule for %s/%s should include verb %q", tc.apiGroup, tc.resource, v)
		}
	}
}

// TestHelmWebhookServicePort verifies that the webhook Service targets port 8081.
func TestHelmWebhookServicePort(t *testing.T) {
	client := newK8sClient(t)
	ns := testNamespace()

	svc, err := client.CoreV1().Services(ns).Get(
		context.Background(), "osmia-webhook", metav1.GetOptions{},
	)
	require.NoError(t, err)

	for _, p := range svc.Spec.Ports {
		if p.Port == 8081 {
			return
		}
	}
	t.Fatalf("webhook Service does not expose port 8081; ports: %v", svc.Spec.Ports)
}
