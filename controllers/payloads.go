package controllers

import (
	"time"

	"k8s.io/apimachinery/pkg/runtime/schema"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
)

const (
	ManagedClusterFinalizer  = "mtv-integrations.open-cluster-management.io/resource-cleanup"
	LabelCNVOperatorInstall  = "acm/cnv-operator-install"
	MTVIntegrationsNamespace = "mtv-integrations"

	// unstructured object field name keys used in provider / permission payloads.
	unstructuredKindKey      = "kind"
	unstructuredNameKey      = "name"
	unstructuredNamespaceKey = "namespace"

	forkliftProviderAPIVersion = "forklift.konveyor.io/v1beta1"
	forkliftProviderKind       = "Provider"
	payloadKeyMetadata         = "metadata"
	payloadKeySpec             = "spec"
)

var TokenWaitDuration = 4 * time.Second

var (
	ClusterPermissionsGVR     = generateGVR("rbac.open-cluster-management.io", "v1alpha1", "clusterpermissions")
	ManagedServiceAccountsGVR = generateGVR(
		"authentication.open-cluster-management.io",
		"v1beta1",
		"managedserviceaccounts")
)
var (
	ProvidersGVR      = generateGVR("forklift.konveyor.io", "v1beta1", "providers")
	ProviderSecretGVR = generateGVR("", "v1", "secrets")
)

func providerPayload(managedCluster *clusterv1.ManagedCluster) map[string]interface{} {
	managedClusterMTV := managedCluster.Name + "-mtv"

	// Safely get the URL from ManagedClusterClientConfigs
	var clusterURL string
	if len(managedCluster.Spec.ManagedClusterClientConfigs) > 0 {
		clusterURL = managedCluster.Spec.ManagedClusterClientConfigs[0].URL
	}

	return map[string]interface{}{
		"apiVersion":        forkliftProviderAPIVersion,
		unstructuredKindKey: forkliftProviderKind,
		"metadata": map[string]interface{}{
			unstructuredNameKey:      managedClusterMTV,
			unstructuredNamespaceKey: MTVIntegrationsNamespace,
		},
		payloadKeySpec: map[string]interface{}{
			"type": "openshift",
			"url":  clusterURL,
			"secret": map[string]interface{}{
				unstructuredNameKey:      managedClusterMTV,
				unstructuredNamespaceKey: MTVIntegrationsNamespace,
			},
		},
	}
}

func clusterPermissionPayload(managedCluster *clusterv1.ManagedCluster, msaaNamespace string) map[string]interface{} {
	managedClusterMTV := managedCluster.Name + "-mtv"
	return map[string]interface{}{
		"apiVersion":        "rbac.open-cluster-management.io/v1alpha1",
		unstructuredKindKey: "ClusterPermission",
		"metadata": map[string]interface{}{
			unstructuredNameKey:      managedClusterMTV,
			unstructuredNamespaceKey: managedCluster.Name,
		},
		payloadKeySpec: map[string]interface{}{
			"clusterRoleBinding": map[string]interface{}{
				"subject": map[string]interface{}{
					unstructuredKindKey:      "ServiceAccount",
					unstructuredNameKey:      managedClusterMTV,
					unstructuredNamespaceKey: msaaNamespace, // The ServiceAccount is created here on the ManagedCluster
				},
				"roleRef": map[string]interface{}{ // This is the documented RBAC for the MTV Provider
					unstructuredKindKey: "ClusterRole",
					unstructuredNameKey: "cluster-admin",
					"apiGroup":          "rbac.authorization.k8s.io",
				},
			},
		},
	}
}

func generateGVR(group string, version string, resource string) schema.GroupVersionResource {
	return schema.GroupVersionResource{
		Group:    group,
		Version:  version,
		Resource: resource,
	}
}
