package charts_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// MCH regenerate-charts rewrites literal hub namespaces and {{ .Values.global.namespace }}
// into broken defaults for lease RBAC. Lease Role/Binding metadata must reference
// mtvIntegrationsHub.namespace instead (see charts/values.yaml).
func TestProxyCCLMLeaseRBACUsesDedicatedHubNamespaceValue(t *testing.T) {
	t.Helper()
	repoRoot := filepath.Join("..", "..")
	for _, file := range []string{
		"charts/templates/mtv-integrations-proxy-cclm-ca-exchange-leases-role.yaml",
		"charts/templates/mtv-integrations-proxy-cclm-ca-exchange-leases-rolebinding.yaml",
	} {
		t.Run(filepath.Base(file), func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(repoRoot, file))
			if err != nil {
				t.Fatalf("read chart template: %v", err)
			}
			content := string(raw)
			if !strings.Contains(content, ".Values.mtvIntegrationsHub.namespace") {
				t.Fatal("expected .Values.mtvIntegrationsHub.namespace for lease Role/RoleBinding metadata namespace")
			}
			if strings.Contains(file, "leases-role.yaml") &&
				strings.Contains(content, ".Values.global.namespace") {
				t.Fatal("lease Role metadata namespace must not use .Values.global.namespace")
			}
			subjectNS := "namespace: {{ .Values.global.namespace }}"
			if strings.Contains(file, "rolebinding") {
				if !strings.Contains(content, subjectNS) {
					t.Fatal("lease RoleBinding subject must use manager ServiceAccount in global.namespace")
				}
			}
		})
	}
}