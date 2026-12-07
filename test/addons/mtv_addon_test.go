// Copyright (c) 2026 Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package addons_test

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"text/template"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

const mtvOperatorPolicyName = "mtv-operator"

// mtvManagerNamespaceExpr is the Helm subject namespace. default keeps
// open-cluster-management when global.namespace is empty.
const mtvManagerNamespaceExpr = `'{{ default "open-cluster-management" .Values.global.namespace }}'`

func mtvChartReplacements() map[string]string {
	return map[string]string{
		"{{ `{{CLUSTER_NAME}}` }}":     "{{CLUSTER_NAME}}",
		"{{`{{MTV_TEMPLATE_START}}`}}": "{{MTV_TEMPLATE_START}}",
		mtvManagerNamespaceExpr:        "open-cluster-management",
	}
}

func TestMTVAddonConfigurationPolicyCreatesForklift(t *testing.T) {
	for _, tc := range []struct {
		name         string
		path         string
		replacements map[string]string
	}{
		{name: "standalone", path: "addons/mtv-addon/mtv-addon-template.yaml", replacements: mtvChartReplacements()},
		{name: "chart", path: "charts/templates/mtv-addon-template.yaml", replacements: mtvChartReplacements()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addon := loadManifest(t, tc.path, tc.replacements)
			manifests := nestedSlice(t, addon, "spec", "agentSpec", "workload", "manifests")
			operatorCount, configurationCount := 0, 0
			for _, raw := range manifests {
				manifest := raw.(map[string]interface{})
				switch manifest["kind"] {
				case "ForkliftController":
					t.Fatal("the addon ManifestWork must not include ForkliftController directly")
				case "Namespace":
					t.Fatal("the addon ManifestWork must not include Namespace directly")
				case "OperatorPolicy":
					operatorCount++
				case "Policy":
					t.Fatal("the addon ManifestWork must not include a hub Policy")
				case "ConfigurationPolicy":
					configurationCount++
					spec := nestedMap(t, manifest, "spec")
					if spec["remediationAction"] != "enforce" {
						t.Fatalf("ConfigurationPolicy must enforce, got %v", spec["remediationAction"])
					}
					if _, ok := spec["object-templates-raw"].(string); !ok {
						t.Fatal("ConfigurationPolicy must include a raw object template")
					}
				}
			}
			if operatorCount != 1 || configurationCount != 1 {
				t.Fatalf("expected one OperatorPolicy and one ConfigurationPolicy, got %d and %d",
					operatorCount, configurationCount)
			}
			configs := nestedSlice(t, addon, "spec", "agentSpec", "manifestConfigs")
			if len(configs) != 2 {
				t.Fatalf("expected OperatorPolicy and ConfigurationPolicy strategies, got %d", len(configs))
			}
			strategies := map[string]string{}
			for _, raw := range configs {
				config := raw.(map[string]interface{})
				id := nestedMap(t, config, "resourceIdentifier")
				strategy := nestedMap(t, config, "updateStrategy")
				strategies[id["resource"].(string)] = strategy["type"].(string)
			}
			if strategies["operatorpolicies"] != "CreateOnly" ||
				strategies["configurationpolicies"] != "CreateOnly" {
				t.Fatalf("unexpected manifest strategies: %#v", strategies)
			}
			deleteOption := nestedMap(t, addon, "spec", "agentSpec", "deleteOption")
			if deleteOption["propagationPolicy"] != "SelectivelyOrphan" {
				t.Fatalf("unexpected ManifestWork delete option: %#v", deleteOption)
			}
		})
	}
}

func TestMTVAddonConfigurationMatchesHelmChart(t *testing.T) {
	repl := mtvChartReplacements()
	standalone := loadManifest(t, "addons/mtv-addon/mtv-addon-template.yaml", repl)
	chart := loadManifest(t, "charts/templates/mtv-addon-template.yaml", repl)
	if !reflect.DeepEqual(addonConfigurationPolicy(t, standalone), addonConfigurationPolicy(t, chart)) {
		t.Fatal("standalone and Helm MTV ConfigurationPolicies have diverged")
	}
}

func TestMTVAddonWorkAgentsCanCreatePolicies(t *testing.T) {
	for _, tc := range []struct {
		name         string
		path         string
		replacements map[string]string
	}{
		{name: "standalone", path: "addons/mtv-addon/mtv-addon-template.yaml", replacements: mtvChartReplacements()},
		{name: "chart", path: "charts/templates/mtv-addon-template.yaml", replacements: mtvChartReplacements()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertAddonWorkAgentsCanCreatePolicies(
				t, tc.path, tc.replacements, "mtv-operator-policy-manager",
				map[string]string{
					"mtv-operator-policy-manager-binding":        "klusterlet-work-sa",
					"mtv-operator-policy-manager-hosted-binding": "klusterlet-{{CLUSTER_NAME}}-work-sa",
				},
			)
		})
	}
}

func TestMTVAddonTemplateDelimiterConfig(t *testing.T) {
	assertAddonTemplateDelimiterConfig(
		t,
		"addons/mtv-addon/mtv-addon.yaml",
		"charts/templates/mtv-clustermanagementaddon.yaml",
		"mtv-operator-template-values",
		"MTV delimiter config must preserve the AddOnTemplate namespace",
	)
}

func TestMTVLeaseRoleBindingSubjectUsesGlobalNamespace(t *testing.T) {
	source, err := os.ReadFile(filepath.Join(repoRoot(), "charts/templates/mtv-addon-template.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(source), "namespace: "+mtvManagerNamespaceExpr) {
		t.Fatal("lease RoleBinding subject must default global.namespace to open-cluster-management")
	}
	chart := loadManifest(t, "charts/templates/mtv-addon-template.yaml", mtvChartReplacements())
	configCP := addonConfigurationPolicy(t, chart)
	raw := nestedMap(t, configCP, "spec")["object-templates-raw"].(string)
	if !strings.Contains(raw, "namespace: open-cluster-management") {
		t.Fatal("lease RoleBinding subject must render to default hub namespace")
	}
	custom := loadManifest(t, "charts/templates/mtv-addon-template.yaml", map[string]string{
		"{{ `{{CLUSTER_NAME}}` }}":     "{{CLUSTER_NAME}}",
		"{{`{{MTV_TEMPLATE_START}}`}}": "{{MTV_TEMPLATE_START}}",
		mtvManagerNamespaceExpr:        "custom-hub",
	})
	customRaw := nestedMap(t, addonConfigurationPolicy(t, custom), "spec")["object-templates-raw"].(string)
	if !strings.Contains(customRaw, "namespace: custom-hub") {
		t.Fatalf("expected custom-hub in RoleBinding subject, got fragment: %s", customRaw[len(customRaw)-200:])
	}
}

func TestMTVConfigurationPolicyOperatorCompliance(t *testing.T) {
	raw := rawMTVPolicyTemplate(t)
	for _, tc := range []struct {
		name          string
		operatorReady bool
		wantObjects   int
	}{
		{name: "operator pending"},
		{name: "operator compliant", operatorReady: true, wantObjects: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects := renderMTVPolicyTemplate(t, raw, tc.operatorReady)
			if len(objects) != tc.wantObjects {
				t.Fatalf("expected %d object templates, got %#v", tc.wantObjects, objects)
			}
			if tc.wantObjects == 0 {
				return
			}
			if nestedMap(t, objects[0], "objectDefinition")["kind"] != "Namespace" {
				t.Fatalf("first template should be Namespace, got %#v", objects[0])
			}
			leaseRole := nestedMap(t, objects[1], "objectDefinition")
			if leaseRole["kind"] != "Role" {
				t.Fatalf("second template should be lease Role, got %#v", leaseRole)
			}
			leaseRoleMeta := nestedMap(t, leaseRole, "metadata")
			if leaseRoleMeta["name"] != "proxy-cclm-ca-exchange-leases" ||
				leaseRoleMeta["namespace"] != "mtv-integrations" {
				t.Fatalf("unexpected lease Role metadata: %#v", leaseRoleMeta)
			}
			leaseRB := nestedMap(t, objects[2], "objectDefinition")
			if leaseRB["kind"] != "RoleBinding" {
				t.Fatalf("third template should be lease RoleBinding, got %#v", leaseRB)
			}
			subjects := nestedSlice(t, leaseRB, "subjects")
			if len(subjects) != 1 {
				t.Fatalf("expected one RoleBinding subject, got %#v", subjects)
			}
			subject := subjects[0].(map[string]interface{})
			if subject["name"] != "mtv-integrations-manager" ||
				subject["namespace"] != "open-cluster-management" {
				t.Fatalf("unexpected RoleBinding subject: %#v", subject)
			}
			fc := nestedMap(t, objects[3], "objectDefinition")
			if fc["kind"] != "ForkliftController" {
				t.Fatalf("fourth template should be ForkliftController, got %#v", fc)
			}
			spec := nestedMap(t, fc, "spec")
			if spec["feature_ocp_live_migration"] != "true" ||
				spec["feature_ui_plugin"] != "true" ||
				spec["feature_validation"] != "true" ||
				spec["feature_volume_populator"] != "true" {
				t.Fatalf("unexpected ForkliftController spec: %#v", spec)
			}
		})
	}
}

func TestMTVConfigurationPolicyPreservesExistingForklift(t *testing.T) {
	objects := renderMTVPolicyTemplate(t, rawMTVPolicyTemplate(t), true, true)
	if len(objects) != 4 {
		t.Fatalf("expected Namespace, lease RBAC, and ForkliftController, got %#v", objects)
	}
	fc := nestedMap(t, objects[3], "objectDefinition")
	metadata := nestedMap(t, fc, "metadata")
	if metadata["name"] != "forklift-controller" || metadata["namespace"] != "openshift-mtv" {
		t.Fatalf("unexpected existing ForkliftController identity: %#v", metadata)
	}
	if _, found, err := unstructured.NestedMap(fc, "spec"); err != nil || found {
		t.Fatalf("existing ForkliftController spec must not be enforced: %v", err)
	}
}

func rawMTVPolicyTemplate(t *testing.T) string {
	t.Helper()
	addon := loadManifest(t, "addons/mtv-addon/mtv-addon-template.yaml", mtvChartReplacements())
	policy := addonConfigurationPolicy(t, addon)
	spec := nestedMap(t, policy, "spec")
	if nestedMap(t, spec, "evaluationInterval")["compliant"] != "1m" {
		t.Fatal("ConfigurationPolicy must reevaluate while waiting")
	}
	raw, ok := spec["object-templates-raw"].(string)
	if !ok {
		t.Fatal("ConfigurationPolicy has no raw object template")
	}
	return strings.ReplaceAll(raw, "{{MTV_TEMPLATE_START}}", "{{")
}

func renderMTVPolicyTemplate(
	t *testing.T, raw string, operatorReady bool, existingFC ...bool,
) []map[string]interface{} {
	t.Helper()
	lookup := func(apiVersion, kind, namespace, name string) interface{} {
		switch kind {
		case "OperatorPolicy":
			if apiVersion != "policy.open-cluster-management.io/v1beta1" ||
				namespace != operatorPolicyNamespace || name != mtvOperatorPolicyName {
				t.Errorf("unexpected OperatorPolicy lookup: %s %s/%s", apiVersion, namespace, name)
			}
			if operatorReady {
				return map[string]interface{}{"status": map[string]interface{}{"compliant": "Compliant"}}
			}
			return ""
		case "ForkliftController":
			if apiVersion != "forklift.konveyor.io/v1beta1" || namespace != "openshift-mtv" ||
				name != "forklift-controller" {
				t.Errorf("unexpected ForkliftController lookup: %s %s/%s", apiVersion, namespace, name)
			}
			if len(existingFC) != 0 && existingFC[0] {
				return map[string]interface{}{
					"metadata": map[string]interface{}{"name": name},
					"spec": map[string]interface{}{
						"feature_ui_plugin": "false",
					},
				}
			}
			return ""
		default:
			t.Errorf("unexpected lookup: %s %s %s/%s", apiVersion, kind, namespace, name)
			return ""
		}
	}
	parsed, err := template.New("mtv").Funcs(template.FuncMap{"lookup": lookup}).Parse(raw)
	if err != nil {
		t.Fatalf("parse MTV policy template: %v", err)
	}
	var rendered bytes.Buffer
	if err := parsed.Execute(&rendered, nil); err != nil {
		t.Fatalf("render MTV policy template: %v", err)
	}
	var objects []map[string]interface{}
	if err := yaml.Unmarshal(rendered.Bytes(), &objects); err != nil {
		t.Fatalf("parse rendered MTV objects: %v\n%s", err, rendered.String())
	}
	return objects
}
