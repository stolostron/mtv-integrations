// Copyright (c) 2026 Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package controllers

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic/fake"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	auth "open-cluster-management.io/managed-serviceaccount/apis/authentication/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var providerCrd = &apiextensionsv1.CustomResourceDefinition{
	ObjectMeta: metav1.ObjectMeta{Name: ProviderCRDName},
	Status: apiextensionsv1.CustomResourceDefinitionStatus{
		Conditions: []apiextensionsv1.CustomResourceDefinitionCondition{
			{
				Type:   apiextensionsv1.Established,
				Status: apiextensionsv1.ConditionTrue,
			},
		},
	},
}

func TestManagedClusterMTVName(t *testing.T) {
	assert.Equal(t, "foo-mtv", managedClusterMTVName("foo"))
}

func TestReconcile_AddsFinalizer(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clusterv1.Install(scheme)
	_ = auth.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = apiextensionsv1.AddToScheme(scheme)

	managedCluster := &clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-cluster",
		},
	}

	k8sClient := clientfake.NewClientBuilder().WithScheme(scheme).
		WithObjects(providerCrd, managedCluster).Build()
	dynClient := fake.NewSimpleDynamicClient(scheme)

	reconciler := &ManagedClusterReconciler{
		Client:        k8sClient,
		Scheme:        scheme,
		DynamicClient: dynClient,
	}

	_, err := reconciler.Reconcile(context.TODO(),
		reconcile.Request{NamespacedName: types.NamespacedName{Name: "test-cluster"}})
	assert.NoError(t, err)

	updated := &clusterv1.ManagedCluster{}
	_ = k8sClient.Get(context.TODO(), types.NamespacedName{Name: "test-cluster"}, updated)
	assert.NotContains(t, updated.Finalizers, ManagedClusterFinalizer)

	managedCluster.SetLabels(map[string]string{LabelCNVOperatorInstall: "true"})
	_ = k8sClient.Update(context.TODO(), managedCluster)
	_, err = reconciler.Reconcile(context.TODO(),
		reconcile.Request{NamespacedName: types.NamespacedName{Name: "test-cluster"}})
	assert.NoError(t, err)
	_ = k8sClient.Get(context.TODO(), types.NamespacedName{Name: "test-cluster"}, updated)
	assert.Contains(t, updated.Finalizers, ManagedClusterFinalizer)
}

func TestReconcile_CreatesManagedServiceAccount(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clusterv1.Install(scheme)
	_ = auth.AddToScheme(scheme)
	_ = apiextensionsv1.AddToScheme(scheme)

	managedCluster := &clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster",
			Labels:     map[string]string{LabelCNVOperatorInstall: "true"},
			Finalizers: []string{ManagedClusterFinalizer},
		},
		Spec: clusterv1.ManagedClusterSpec{
			ManagedClusterClientConfigs: []clusterv1.ClientConfig{
				{URL: "https://example.com"},
			},
		},
	}

	k8sClient := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(providerCrd, managedCluster).Build()
	dynClient := fake.NewSimpleDynamicClient(scheme)

	reconciler := &ManagedClusterReconciler{
		Client:        k8sClient,
		Scheme:        scheme,
		DynamicClient: dynClient,
	}

	_, err := reconciler.Reconcile(context.TODO(),
		reconcile.Request{NamespacedName: types.NamespacedName{Name: "test-cluster"}})
	assert.NoError(t, err)

	msa := &auth.ManagedServiceAccount{}
	err = k8sClient.Get(context.TODO(), types.NamespacedName{Name: "test-cluster-mtv", Namespace: "test-cluster"}, msa)
	assert.NoError(t, err)
	assert.Equal(t, "test-cluster-mtv", msa.Name)
	assert.Equal(t, "test-cluster", msa.Namespace)
	assert.True(t, msa.Spec.Rotation.Enabled)
	assert.Equal(t, time.Minute*60, msa.Spec.Rotation.Validity.Duration)
}

func TestReconcile_CreatesClusterPermission(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clusterv1.Install(scheme), "test scheme must register clusterv1")
	require.NoError(t, auth.AddToScheme(scheme), "test scheme must register MSA APIs")
	require.NoError(t, corev1.AddToScheme(scheme), "test scheme must register corev1")
	require.NoError(t, apiextensionsv1.AddToScheme(scheme), "test scheme must register apiextensions")
	require.NoError(t, appsv1.AddToScheme(scheme), "test scheme must register appsv1")

	managedCluster := &clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster",
			Labels:     map[string]string{LabelCNVOperatorInstall: "true"},
			Finalizers: []string{ManagedClusterFinalizer},
		},
		Spec: clusterv1.ManagedClusterSpec{
			ManagedClusterClientConfigs: []clusterv1.ClientConfig{
				{URL: "https://example.com"},
			},
		},
	}

	defaultNamespace := "open-cluster-management-agent-addon"

	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "managed-serviceaccount-addon-agent",
			Namespace: defaultNamespace,
		},
	}

	k8sClient := clientfake.NewClientBuilder().WithScheme(scheme).
		WithObjects(providerCrd, managedCluster, deployment).Build()
	dynClient := fake.NewSimpleDynamicClient(scheme)

	reconciler := &ManagedClusterReconciler{
		Client:        k8sClient,
		Scheme:        scheme,
		DynamicClient: dynClient,
	}

	_, err := reconciler.Reconcile(context.TODO(),
		reconcile.Request{NamespacedName: types.NamespacedName{Name: "test-cluster"}})
	assert.NoError(t, err)

	msa := &auth.ManagedServiceAccount{}
	err = k8sClient.Get(context.TODO(), types.NamespacedName{Name: "test-cluster-mtv", Namespace: "test-cluster"}, msa)
	assert.NoError(t, err)
	assert.Equal(t, "test-cluster-mtv", msa.Name)
	assert.Equal(t, "test-cluster", msa.Namespace)
	assert.True(t, msa.Spec.Rotation.Enabled)
	assert.Equal(t, time.Minute*60, msa.Spec.Rotation.Validity.Duration)

	// The next reconcile results in the create of the ClusterPermission
	_, err = reconciler.Reconcile(context.TODO(),
		reconcile.Request{NamespacedName: types.NamespacedName{Name: "test-cluster"}})
	assert.NoError(t, err)

	// Check that the ClusterPermission was created in the fake dynamic client
	u, err := dynClient.Resource(ClusterPermissionsGVR).Namespace("test-cluster").Get(context.TODO(),
		"test-cluster-mtv", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.NotNil(t, u)
	assert.Equal(t, "test-cluster-mtv", u.GetName())
	assert.Equal(t, "test-cluster", u.GetNamespace())

	// Compare the spec of the ClusterPermission with the expected payload from payloads.go
	expectedSpec := clusterPermissionPayload(managedCluster,
		defaultNamespace) // assuming this function exists in payloads.go
	actualSpec, found, err := unstructured.NestedMap(u.Object, "spec")
	assert.NoError(t, err)
	assert.True(t, found, "spec field not found in ClusterPermission")
	assert.Equal(t, expectedSpec["spec"], actualSpec)
	// break down nested maps to avoid long lines
	expectedSpecMap := expectedSpec["spec"].(map[string]interface{})
	expectedCRB := expectedSpecMap["clusterRoleBinding"].(map[string]interface{})
	expectedSubject := expectedCRB["subject"].(map[string]interface{})
	assert.Equal(t, expectedSubject["namespace"], defaultNamespace)
}

func TestReconcile_CreatesProvider(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clusterv1.Install(scheme)
	_ = auth.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = apiextensionsv1.AddToScheme(scheme)
	_ = appsv1.AddToScheme(scheme)

	managedCluster := &clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster",
			Labels:     map[string]string{LabelCNVOperatorInstall: "true"},
			Finalizers: []string{ManagedClusterFinalizer},
		},
		Spec: clusterv1.ManagedClusterSpec{
			ManagedClusterClientConfigs: []clusterv1.ClientConfig{
				{URL: "https://example.com"},
			},
		},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-mtv",
			Namespace: "test-cluster",
		},
		Data: map[string][]byte{
			"token":              []byte("test-token"),
			"ca.crt":             []byte("test-ca"),
			"insecureSkipVerify": []byte("false"),
			"url":                []byte("https://api.example.com:6443"),
		},
	}
	defaultNamespace := "open-cluster-management-agent-addon"
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "managed-serviceaccount-addon-agent",
			Namespace: defaultNamespace,
		},
	}

	k8sClient := clientfake.NewClientBuilder().WithScheme(scheme).
		WithObjects(providerCrd, managedCluster, secret, deployment).Build()
	dynClient := fake.NewSimpleDynamicClient(scheme)

	reconciler := &ManagedClusterReconciler{
		Client:        k8sClient,
		Scheme:        scheme,
		DynamicClient: dynClient,
	}

	_, err := reconciler.Reconcile(context.TODO(),
		reconcile.Request{NamespacedName: types.NamespacedName{Name: "test-cluster"}})
	assert.NoError(t, err)

	msa := &auth.ManagedServiceAccount{}
	err = k8sClient.Get(context.TODO(),
		types.NamespacedName{Name: "test-cluster-mtv", Namespace: "test-cluster"}, msa)
	assert.NoError(t, err)
	assert.Equal(t, "test-cluster-mtv", msa.Name)
	assert.Equal(t, "test-cluster", msa.Namespace)
	assert.True(t, msa.Spec.Rotation.Enabled)
	assert.Equal(t, time.Minute*60, msa.Spec.Rotation.Validity.Duration)

	// The next reconcile results in the create of the ClusterPermission
	assert.NoError(t, err)

	// Set the correct status on the ManagedServiceAccount
	msa = &auth.ManagedServiceAccount{}
	err = k8sClient.Get(context.TODO(),
		types.NamespacedName{Name: "test-cluster-mtv", Namespace: "test-cluster"}, msa)
	assert.NoError(t, err)
	msa.Status.TokenSecretRef = &auth.SecretRef{Name: "test-cluster-mtv"}
	// use Update and not Status().Update as the fake client did not create a sub-resource
	err = k8sClient.Update(context.TODO(), msa)
	assert.NoError(t, err)

	// This reconcile will create the Providera if the secret is present and the ManagedServiceAccount
	// has the correct status tokenSecretRef
	_, err = reconciler.Reconcile(context.TODO(),
		reconcile.Request{NamespacedName: types.NamespacedName{Name: "test-cluster"}})
	assert.NoError(t, err)
	// Check that the Provider was created in the fake dynamic client
	u, err := dynClient.Resource(ProvidersGVR).Namespace("mtv-integrations").Get(context.TODO(),
		"test-cluster-mtv", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.NotNil(t, u)
	assert.Equal(t, "test-cluster-mtv", u.GetName())
	assert.Equal(t, "mtv-integrations", u.GetNamespace())
	// Check that the Provider secret was created with MSA token and CA
	providerSecret := &corev1.Secret{}
	err = k8sClient.Get(context.TODO(),
		types.NamespacedName{Name: "test-cluster-mtv", Namespace: "mtv-integrations"}, providerSecret)
	assert.NoError(t, err)
	assert.Equal(t, []byte("test-ca"), providerSecret.Data["cacert"])
	assert.Equal(t, []byte("test-token"), providerSecret.Data["token"])
}

func TestCleanupManagedClusterResources_RemovesFinalizer(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clusterv1.Install(scheme)
	_ = auth.AddToScheme(scheme)
	_ = apiextensionsv1.AddToScheme(scheme)

	managedCluster := &clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster",
			Finalizers: []string{ManagedClusterFinalizer},
		},
	}

	k8sClient := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(providerCrd, managedCluster).Build()
	dynClient := fake.NewSimpleDynamicClient(scheme)

	reconciler := &ManagedClusterReconciler{
		Client:        k8sClient,
		Scheme:        scheme,
		DynamicClient: dynClient,
	}

	err := reconciler.cleanupManagedClusterResources(context.TODO(), managedCluster)
	assert.NoError(t, err)

	updated := &clusterv1.ManagedCluster{}
	_ = k8sClient.Get(context.TODO(), types.NamespacedName{Name: "test-cluster"}, updated)
	assert.NotContains(t, updated.Finalizers, ManagedClusterFinalizer)
}

func TestCleanupManagedClusterResources_DeletesResources(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clusterv1.Install(scheme)
	_ = auth.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	managedCluster := &clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster",
			Finalizers: []string{ManagedClusterFinalizer},
		},
	}

	// Seed the dynamic client with resources that should be deleted.
	cp := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "rbac.open-cluster-management.io/v1alpha1",
		"kind":       "ClusterPermission",
		"metadata": map[string]interface{}{
			"name":      "test-cluster-mtv",
			"namespace": "test-cluster",
		},
	}}
	msa := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "authentication.open-cluster-management.io/v1beta1",
		"kind":       "ManagedServiceAccount",
		"metadata": map[string]interface{}{
			"name":      "test-cluster-mtv",
			"namespace": "test-cluster",
		},
	}}
	secret := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]interface{}{
			"name":      "test-cluster-mtv",
			"namespace": MTVIntegrationsNamespace,
		},
	}}
	provider := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": forkliftProviderAPIVersion,
		"kind":       forkliftProviderKind,
		"metadata": map[string]interface{}{
			"name":      "test-cluster-mtv",
			"namespace": MTVIntegrationsNamespace,
		},
	}}

	k8sClient := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(managedCluster).Build()
	dynClient := fake.NewSimpleDynamicClient(scheme, cp, msa, secret, provider)

	reconciler := &ManagedClusterReconciler{
		Client:        k8sClient,
		Scheme:        scheme,
		DynamicClient: dynClient,
	}

	err := reconciler.cleanupManagedClusterResources(context.TODO(), managedCluster)
	assert.NoError(t, err)

	// Verify each resource is deleted from the fake dynamic client.
	_, err = dynClient.Resource(ClusterPermissionsGVR).Namespace("test-cluster").Get(
		context.TODO(), "test-cluster-mtv", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "expected NotFound for ClusterPermission, got err=%v", err)

	// The managed service account must be in managedCluster namespace and name should be "-mtv" suffix
	_, err = dynClient.Resource(ManagedServiceAccountsGVR).Namespace("test-cluster").Get(
		context.TODO(), "test-cluster-mtv", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "expected NotFound for ManagedServiceAccount, got err=%v", err)

	// The provider secret must be in mtv-integrations namespace and name should be "-mtv" suffix
	_, err = dynClient.Resource(ProviderSecretGVR).Namespace(MTVIntegrationsNamespace).Get(
		context.TODO(), "test-cluster-mtv", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "expected NotFound for Provider Secret, got err=%v", err)

	// The provider must be in mtv-integrations namespace and name should be "-mtv" suffix
	_, err = dynClient.Resource(ProvidersGVR).Namespace(MTVIntegrationsNamespace).Get(
		context.TODO(), "test-cluster-mtv", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "expected NotFound for Provider, got err=%v", err)

	// Also verify the finalizer is removed.
	updated := &clusterv1.ManagedCluster{}
	_ = k8sClient.Get(context.TODO(), types.NamespacedName{Name: "test-cluster"}, updated)
	assert.NotContains(t, updated.Finalizers, ManagedClusterFinalizer)
}

func TestManagedClusterReconciler_checkProviderCRD(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))

	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: ProviderCRDName},
		Status: apiextensionsv1.CustomResourceDefinitionStatus{
			Conditions: []apiextensionsv1.CustomResourceDefinitionCondition{
				{
					Type:   apiextensionsv1.Established,
					Status: apiextensionsv1.ConditionFalse,
				},
			},
		},
	}

	t.Run("CRD does not exist", func(t *testing.T) {
		client := clientfake.NewClientBuilder().WithScheme(scheme).Build()
		r := &ManagedClusterReconciler{Client: client, Scheme: scheme}
		ok, err := r.checkProviderCRD(context.Background())
		require.NoError(t, err)
		require.False(t, ok, "Should return false when CRD does not exist")
	})

	t.Run("CRD exists but not established", func(t *testing.T) {
		client := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(crd).Build()
		r := &ManagedClusterReconciler{Client: client, Scheme: scheme}
		ok, err := r.checkProviderCRD(context.Background())
		require.NoError(t, err)
		require.False(t, ok, "Should return false when CRD exists but is not established")
	})

	t.Run("CRD exists and is established", func(t *testing.T) {
		client := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(providerCrd).Build()
		r := &ManagedClusterReconciler{Client: client, Scheme: scheme}
		ok, err := r.checkProviderCRD(context.Background())
		require.NoError(t, err)
		require.True(t, ok, "Should return true when CRD is established")
	})
}

// Additional tests to increase coverage

func TestReconcile_SkipsWhenCRDNotEstablished(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clusterv1.Install(scheme)
	_ = apiextensionsv1.AddToScheme(scheme)

	// Create a CRD that is not established
	notEstablishedCrd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: ProviderCRDName},
		Status: apiextensionsv1.CustomResourceDefinitionStatus{
			Conditions: []apiextensionsv1.CustomResourceDefinitionCondition{
				{
					Type:   apiextensionsv1.Established,
					Status: apiextensionsv1.ConditionFalse,
				},
			},
		},
	}

	managedCluster := &clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "test-cluster",
			Labels: map[string]string{LabelCNVOperatorInstall: "true"},
		},
	}

	k8sClient := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(notEstablishedCrd, managedCluster).Build()
	dynClient := fake.NewSimpleDynamicClient(scheme)

	reconciler := &ManagedClusterReconciler{
		Client:        k8sClient,
		Scheme:        scheme,
		DynamicClient: dynClient,
	}

	result, err := reconciler.Reconcile(context.TODO(),
		reconcile.Request{NamespacedName: types.NamespacedName{Name: "test-cluster"}})

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
}

func TestReconcile_HandlesClusterWithoutLabel(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clusterv1.Install(scheme)
	_ = apiextensionsv1.AddToScheme(scheme)

	managedCluster := &clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-cluster",
			// No CNV operator install label
		},
	}

	k8sClient := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(providerCrd, managedCluster).Build()
	dynClient := fake.NewSimpleDynamicClient(scheme)

	reconciler := &ManagedClusterReconciler{
		Client:        k8sClient,
		Scheme:        scheme,
		DynamicClient: dynClient,
	}

	result, err := reconciler.Reconcile(context.TODO(),
		reconcile.Request{NamespacedName: types.NamespacedName{Name: "test-cluster"}})

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
}

func TestReconcile_ErrorHandling(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clusterv1.Install(scheme)
	_ = apiextensionsv1.AddToScheme(scheme)

	// Test with non-existent cluster
	k8sClient := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(providerCrd).Build()
	dynClient := fake.NewSimpleDynamicClient(scheme)

	reconciler := &ManagedClusterReconciler{
		Client:        k8sClient,
		Scheme:        scheme,
		DynamicClient: dynClient,
	}

	result, err := reconciler.Reconcile(context.TODO(),
		reconcile.Request{NamespacedName: types.NamespacedName{Name: "non-existent-cluster"}})

	assert.NoError(t, err) // Should not error on NotFound
	assert.Equal(t, ctrl.Result{}, result)
}

func TestHelperMethods(t *testing.T) {
	// Test shouldCleanupCluster
	t.Run("shouldCleanupCluster", func(t *testing.T) {
		reconciler := &ManagedClusterReconciler{}

		// Test with deletion timestamp and finalizer
		clusterWithDeletion := &clusterv1.ManagedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "test",
				DeletionTimestamp: &metav1.Time{Time: time.Now()},
				Finalizers:        []string{ManagedClusterFinalizer},
			},
		}
		assert.True(t, reconciler.shouldCleanupCluster(clusterWithDeletion))

		// Test with deletion timestamp but WITHOUT finalizer (race condition:
		// cluster deleted before finalizer could be added). Should still cleanup
		// so that any already-created Provider is removed.
		clusterDeletingNoFinalizer := &clusterv1.ManagedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "test",
				DeletionTimestamp: &metav1.Time{Time: time.Now()},
				Labels:            map[string]string{LabelCNVOperatorInstall: "true"},
			},
		}
		assert.True(t, reconciler.shouldCleanupCluster(clusterDeletingNoFinalizer))

		// Test without label but with finalizer
		clusterWithoutLabel := &clusterv1.ManagedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "test",
				Finalizers: []string{ManagedClusterFinalizer},
			},
		}
		assert.True(t, reconciler.shouldCleanupCluster(clusterWithoutLabel))

		// Test with label and no finalizer (active cluster, not being deleted)
		clusterWithLabel := &clusterv1.ManagedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "test",
				Labels: map[string]string{LabelCNVOperatorInstall: "true"},
			},
		}
		assert.False(t, reconciler.shouldCleanupCluster(clusterWithLabel))
	})

	// Test shouldManageCluster
	t.Run("shouldManageCluster", func(t *testing.T) {
		reconciler := &ManagedClusterReconciler{}

		clusterWithLabel := &clusterv1.ManagedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{LabelCNVOperatorInstall: "true"},
			},
		}
		assert.True(t, reconciler.shouldManageCluster(clusterWithLabel))

		clusterWithoutLabel := &clusterv1.ManagedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{},
			},
		}
		assert.False(t, reconciler.shouldManageCluster(clusterWithoutLabel))

		// Test with label but being deleted - should NOT manage
		clusterDeletingWithLabel := &clusterv1.ManagedCluster{
			ObjectMeta: metav1.ObjectMeta{
				DeletionTimestamp: &metav1.Time{Time: time.Now()},
				Labels:            map[string]string{LabelCNVOperatorInstall: "true"},
				Finalizers:        []string{"some-finalizer"},
			},
		}
		assert.False(t, reconciler.shouldManageCluster(clusterDeletingWithLabel))
	})
}

func TestAdvisorClusterPermissionPayload(t *testing.T) {
	mc := &clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster"},
	}
	payload := advisorClusterPermissionPayload(mc, "open-cluster-management")

	assert.Equal(t, clusterPermissionAPIVersion, payload[payloadKeyAPIVersion])
	assert.Equal(t, clusterPermissionKind, payload[payloadKeyKind])

	meta := payload[payloadKeyMetadata].(map[string]interface{})
	assert.Equal(t, "test-cluster-mtv-advisor", meta[payloadKeyName])
	assert.Equal(t, "test-cluster", meta[payloadKeyNamespace])

	spec := payload[payloadKeySpec].(map[string]interface{})
	crb := spec["clusterRoleBinding"].(map[string]interface{})
	subject := crb["subject"].(map[string]interface{})
	assert.Equal(t, "ServiceAccount", subject[payloadKeyKind])
	assert.Equal(t, "mtv-integrations-manager", subject[payloadKeyName])
	assert.Equal(t, "open-cluster-management", subject[payloadKeyNamespace])

	roleRef := crb["roleRef"].(map[string]interface{})
	assert.Equal(t, "acm-vm-extended:admin", roleRef[payloadKeyName])
}

func TestReconcile_CreatesAdvisorClusterPermission(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clusterv1.Install(scheme), "test scheme must register clusterv1")
	require.NoError(t, auth.AddToScheme(scheme), "test scheme must register MSA APIs")
	require.NoError(t, corev1.AddToScheme(scheme), "test scheme must register corev1")
	require.NoError(t, apiextensionsv1.AddToScheme(scheme), "test scheme must register apiextensions")
	require.NoError(t, appsv1.AddToScheme(scheme), "test scheme must register appsv1")

	managedCluster := &clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster",
			Labels:     map[string]string{LabelCNVOperatorInstall: "true"},
			Finalizers: []string{ManagedClusterFinalizer},
		},
		Spec: clusterv1.ManagedClusterSpec{
			ManagedClusterClientConfigs: []clusterv1.ClientConfig{{URL: "https://example.com"}},
		},
	}

	msaaNamespace := "open-cluster-management-agent-addon"
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "managed-serviceaccount-addon-agent",
			Namespace: msaaNamespace,
		},
	}

	k8sClient := clientfake.NewClientBuilder().WithScheme(scheme).
		WithObjects(providerCrd, managedCluster, deployment).Build()
	dynClient := fake.NewSimpleDynamicClient(scheme)

	reconciler := &ManagedClusterReconciler{
		Client:           k8sClient,
		Scheme:           scheme,
		DynamicClient:    dynClient,
		ManagerNamespace: "open-cluster-management",
	}

	// First reconcile creates the MSA.
	_, err := reconciler.Reconcile(context.TODO(),
		reconcile.Request{NamespacedName: types.NamespacedName{Name: "test-cluster"}})
	require.NoError(t, err)

	// Second reconcile creates the ClusterPermissions.
	_, err = reconciler.Reconcile(context.TODO(),
		reconcile.Request{NamespacedName: types.NamespacedName{Name: "test-cluster"}})
	assert.NoError(t, err)

	// MTV ClusterPermission
	u, err := dynClient.Resource(ClusterPermissionsGVR).Namespace("test-cluster").Get(
		context.TODO(), "test-cluster-mtv", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Equal(t, "test-cluster-mtv", u.GetName())

	// Advisor ClusterPermission
	adv, err := dynClient.Resource(ClusterPermissionsGVR).Namespace("test-cluster").Get(
		context.TODO(), "test-cluster-mtv-advisor", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Equal(t, "test-cluster-mtv-advisor", adv.GetName())

	// Verify advisor subject namespace matches ManagerNamespace.
	ns, _, _ := unstructured.NestedString(adv.Object,
		"spec", "clusterRoleBinding", "subject", "namespace")
	assert.Equal(t, "open-cluster-management", ns)
}

func TestReconcile_SkipsAdvisorClusterPermission_WhenNoLabel(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clusterv1.Install(scheme)
	_ = auth.AddToScheme(scheme)
	_ = apiextensionsv1.AddToScheme(scheme)
	_ = appsv1.AddToScheme(scheme)

	// Cluster without the CNV label.
	managedCluster := &clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster",
			Labels:     map[string]string{LabelCNVOperatorInstall: "false"},
			Finalizers: []string{ManagedClusterFinalizer},
		},
	}

	k8sClient := clientfake.NewClientBuilder().WithScheme(scheme).
		WithObjects(providerCrd, managedCluster).Build()
	dynClient := fake.NewSimpleDynamicClient(scheme)

	reconciler := &ManagedClusterReconciler{
		Client:           k8sClient,
		Scheme:           scheme,
		DynamicClient:    dynClient,
		ManagerNamespace: "open-cluster-management",
	}

	_, err := reconciler.Reconcile(context.TODO(),
		reconcile.Request{NamespacedName: types.NamespacedName{Name: "test-cluster"}})
	assert.NoError(t, err)

	// Advisor ClusterPermission must NOT be created.
	_, err = dynClient.Resource(ClusterPermissionsGVR).Namespace("test-cluster").Get(
		context.TODO(), "test-cluster-mtv-advisor", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))
}

func TestCleanupManagedClusterResources_DeletesAdvisorClusterPermission(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clusterv1.Install(scheme)
	_ = auth.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	managedCluster := &clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster",
			Finalizers: []string{ManagedClusterFinalizer},
		},
	}

	cp := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": clusterPermissionAPIVersion,
		"kind":       clusterPermissionKind,
		"metadata":   map[string]interface{}{"name": "test-cluster-mtv", "namespace": "test-cluster"},
	}}
	cpAdvisor := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": clusterPermissionAPIVersion,
		"kind":       clusterPermissionKind,
		"metadata":   map[string]interface{}{"name": "test-cluster-mtv-advisor", "namespace": "test-cluster"},
	}}

	k8sClient := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(managedCluster).Build()
	dynClient := fake.NewSimpleDynamicClient(scheme, cp, cpAdvisor)

	reconciler := &ManagedClusterReconciler{
		Client:        k8sClient,
		Scheme:        scheme,
		DynamicClient: dynClient,
	}

	err := reconciler.cleanupManagedClusterResources(context.TODO(), managedCluster)
	assert.NoError(t, err)

	_, err = dynClient.Resource(ClusterPermissionsGVR).Namespace("test-cluster").Get(
		context.TODO(), "test-cluster-mtv", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))

	_, err = dynClient.Resource(ClusterPermissionsGVR).Namespace("test-cluster").Get(
		context.TODO(), "test-cluster-mtv-advisor", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))
}

func TestSecretNeedsUpdate(t *testing.T) {
	reconciler := &ManagedClusterReconciler{}

	// Test when secrets are different
	secret1 := &corev1.Secret{
		Data: map[string][]byte{
			"cacert": []byte("cert1"),
			"token":  []byte("token1"),
		},
	}

	secret2 := &corev1.Secret{
		Data: map[string][]byte{
			"ca.crt": []byte("cert2"),
			"token":  []byte("token2"),
		},
	}

	assert.True(t, reconciler.secretNeedsUpdate(secret1, secret2))

	// Test when secrets are the same
	secret3 := &corev1.Secret{
		Data: map[string][]byte{
			"cacert": []byte("cert1"),
			"token":  []byte("token1"),
		},
	}

	secret4 := &corev1.Secret{
		Data: map[string][]byte{
			"ca.crt": []byte("cert1"),
			"token":  []byte("token1"),
		},
	}

	assert.False(t, reconciler.secretNeedsUpdate(secret3, secret4))

	secret4.ResourceVersion = "7"
	secret3.Annotations = map[string]string{
		providerSyncedMSATokenRVAnnotation: "7",
	}
	assert.False(t, reconciler.secretNeedsUpdate(secret3, secret4),
		"matching data and synced RV annotation should not need update")

	secret3.Annotations = nil
	assert.True(t, reconciler.secretNeedsUpdate(secret3, secret4),
		"legacy hub secrets with matching token/CA still need the synced RV annotation")
}

func TestUpdateProviderSecret_PreservesCustomCAAndSyncsToken(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)

	clusterCA := testCertPEM(t, 1)
	customCA := testCertPEM(t, 2)
	bundle := concatPEM(customCA, clusterCA)

	providerSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-mtv",
			Namespace: MTVIntegrationsNamespace,
		},
		Data: map[string][]byte{
			"cacert": bundle,
			"token":  []byte("old-token"),
		},
	}
	k8sClient := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(providerSecret).Build()
	reconciler := &ManagedClusterReconciler{Client: k8sClient, Scheme: scheme}

	sourceSecret := &corev1.Secret{
		Data: map[string][]byte{
			"ca.crt": clusterCA,
			"token":  []byte("new-token"),
		},
	}

	err := reconciler.updateProviderSecret(context.TODO(), providerSecret, sourceSecret)
	require.NoError(t, err)

	updated := &corev1.Secret{}
	err = k8sClient.Get(context.TODO(), types.NamespacedName{
		Name: "test-cluster-mtv", Namespace: MTVIntegrationsNamespace,
	}, updated)
	require.NoError(t, err)
	assert.Equal(t, []byte("new-token"), updated.Data["token"])
	assert.Equal(t, bundle, updated.Data["cacert"])
}

func TestIsMTVManagedServiceAccountTokenSecret(t *testing.T) {
	t.Run("accepts labeled mtv MSA token secret", func(t *testing.T) {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "cluster-a-mtv-token-abc",
				Namespace: "cluster-a",
				Labels: map[string]string{
					labelMSAIsManagedServiceAccount: "true",
					labelMSAName:                    "cluster-a-mtv",
				},
			},
		}
		assert.True(t, isMTVManagedServiceAccountTokenSecret(secret),
			"labeled *-mtv MSA token secrets in the cluster namespace should enqueue reconciliation")
	})

	t.Run("rejects non-mtv MSA secrets", func(t *testing.T) {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "other-token",
				Namespace: "cluster-a",
				Labels: map[string]string{
					labelMSAIsManagedServiceAccount: "true",
					labelMSAName:                    "other-msa",
				},
			},
		}
		assert.False(t, isMTVManagedServiceAccountTokenSecret(secret),
			"non-MTV MSA token secrets must not trigger ManagedCluster reconciliation")
	})
}

func TestMapMSATokenSecretToManagedCluster(t *testing.T) {
	reconciler := &ManagedClusterReconciler{}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cluster-a-mtv-token",
			Namespace: "cluster-a",
			Labels: map[string]string{
				labelMSAIsManagedServiceAccount: "true",
				labelMSAName:                    "cluster-a-mtv",
			},
		},
	}

	reqs := reconciler.mapMSATokenSecretToManagedCluster(context.TODO(), secret)
	require.Len(t, reqs, 1, "MSA token secret watch should enqueue the owning ManagedCluster")
	assert.Equal(t, "cluster-a", reqs[0].Name,
		"enqueue request must target the cluster name derived from the *-mtv MSA")
}

func TestReconcile_UpdatesProviderSecretOnTokenRotation(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clusterv1.Install(scheme), "test scheme must register clusterv1")
	require.NoError(t, auth.AddToScheme(scheme), "test scheme must register MSA APIs")
	require.NoError(t, corev1.AddToScheme(scheme), "test scheme must register corev1")
	require.NoError(t, apiextensionsv1.AddToScheme(scheme), "test scheme must register apiextensions")
	require.NoError(t, appsv1.AddToScheme(scheme), "test scheme must register appsv1")

	managedCluster := &clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster",
			Labels:     map[string]string{LabelCNVOperatorInstall: "true"},
			Finalizers: []string{ManagedClusterFinalizer},
		},
		Spec: clusterv1.ManagedClusterSpec{
			ManagedClusterClientConfigs: []clusterv1.ClientConfig{
				{URL: "https://example.com"},
			},
		},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-mtv",
			Namespace: "test-cluster",
		},
		Data: map[string][]byte{
			"token":  []byte("token-v1"),
			"ca.crt": []byte("test-ca"),
		},
	}
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "managed-serviceaccount-addon-agent",
			Namespace: "open-cluster-management-agent-addon",
		},
	}

	k8sClient := clientfake.NewClientBuilder().WithScheme(scheme).
		WithObjects(providerCrd, managedCluster, secret, deployment).Build()

	provider := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": forkliftProviderAPIVersion,
		"kind":       forkliftProviderKind,
		"metadata": map[string]interface{}{
			"name":      "test-cluster-mtv",
			"namespace": MTVIntegrationsNamespace,
		},
	}}
	dynClient := fake.NewSimpleDynamicClient(scheme, provider)

	reconciler := &ManagedClusterReconciler{
		Client:        k8sClient,
		Scheme:        scheme,
		DynamicClient: dynClient,
	}

	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "test-cluster"}}
	_, err := reconciler.Reconcile(context.TODO(), req)
	require.NoError(t, err, "initial reconcile should create the MTV ManagedServiceAccount")

	msa := &auth.ManagedServiceAccount{}
	require.NoError(t, k8sClient.Get(context.TODO(),
		types.NamespacedName{Name: "test-cluster-mtv", Namespace: "test-cluster"}, msa),
		"ManagedServiceAccount must exist after the first reconcile")
	msa.Status.TokenSecretRef = &auth.SecretRef{Name: "test-cluster-mtv"}
	require.NoError(t, k8sClient.Update(context.TODO(), msa),
		"test must set TokenSecretRef so the token secret is considered ready")

	result, err := reconciler.Reconcile(context.TODO(), req)
	require.NoError(t, err, "reconcile with token ready should sync the hub provider secret")
	assert.Equal(t, msaTokenResyncInterval, result.RequeueAfter,
		"active clusters should periodic requeue for MSA token resync")

	providerSecret := &corev1.Secret{}
	require.NoError(t, k8sClient.Get(context.TODO(),
		types.NamespacedName{Name: "test-cluster-mtv", Namespace: MTVIntegrationsNamespace}, providerSecret),
		"hub provider secret must exist after token sync")
	assert.Equal(t, []byte("token-v1"), providerSecret.Data["token"],
		"hub provider secret should mirror the MSA token before rotation")

	providerBeforeRotation, err := dynClient.Resource(ProvidersGVR).Namespace(MTVIntegrationsNamespace).Get(
		context.TODO(), "test-cluster-mtv", metav1.GetOptions{})
	require.NoError(t, err, "Forklift Provider must exist before rotation")
	annotationBeforeRotation := providerBeforeRotation.GetAnnotations()[providerTokenSyncAnnotation]

	secret.Data["token"] = []byte("token-v2")
	require.NoError(t, k8sClient.Update(context.TODO(), secret),
		"test must update the spoke MSA token secret for rotation")

	_, err = reconciler.Reconcile(context.TODO(), req)
	require.NoError(t, err, "reconcile after rotation must sync token and nudge the Provider")

	require.NoError(t, k8sClient.Get(context.TODO(),
		types.NamespacedName{Name: "test-cluster-mtv", Namespace: MTVIntegrationsNamespace}, providerSecret),
		"hub provider secret must remain readable after rotation")
	assert.Equal(t, []byte("token-v2"), providerSecret.Data["token"],
		"token rotation must copy the new MSA token into the hub provider secret")

	updatedProvider, err := dynClient.Resource(ProvidersGVR).Namespace(MTVIntegrationsNamespace).Get(
		context.TODO(), "test-cluster-mtv", metav1.GetOptions{})
	require.NoError(t, err, "Forklift Provider must exist after rotation reconcile")
	annotationAfterRotation := updatedProvider.GetAnnotations()[providerTokenSyncAnnotation]
	assert.NotEmpty(t, annotationAfterRotation,
		"Forklift Provider must be nudged after the hub secret token changes")
	assert.NotEqual(t, annotationBeforeRotation, annotationAfterRotation,
		"token rotation must refresh the Provider token-sync annotation")

	settingsAfter, found, err := unstructured.NestedStringMap(
		updatedProvider.Object, "spec", "settings")
	require.NoError(t, err, "Provider spec.settings must be readable after the token nudge")
	require.True(t, found, "token nudge must patch Provider spec.settings for Forklift predicate")
	assert.NotEmpty(t, settingsAfter[providerTokenSyncSettingsKey],
		"settings must record the token sync instant so generation advances")
}

func TestReconcile_SkipsProviderWhenMSATokenSecretPending(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clusterv1.Install(scheme), "test scheme must register clusterv1")
	require.NoError(t, auth.AddToScheme(scheme), "test scheme must register MSA APIs")
	require.NoError(t, corev1.AddToScheme(scheme), "test scheme must register corev1")
	require.NoError(t, apiextensionsv1.AddToScheme(scheme), "test scheme must register apiextensions")
	require.NoError(t, appsv1.AddToScheme(scheme), "test scheme must register appsv1")

	managedCluster := &clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "pending-token-cluster",
			Labels:     map[string]string{LabelCNVOperatorInstall: "true"},
			Finalizers: []string{ManagedClusterFinalizer},
		},
		Spec: clusterv1.ManagedClusterSpec{
			ManagedClusterClientConfigs: []clusterv1.ClientConfig{{URL: "https://example.com"}},
		},
	}
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "managed-serviceaccount-addon-agent",
			Namespace: "open-cluster-management-agent-addon",
		},
	}

	k8sClient := clientfake.NewClientBuilder().WithScheme(scheme).
		WithObjects(providerCrd, managedCluster, deployment).Build()
	dynClient := fake.NewSimpleDynamicClient(scheme)

	reconciler := &ManagedClusterReconciler{
		Client:        k8sClient,
		Scheme:        scheme,
		DynamicClient: dynClient,
	}

	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "pending-token-cluster"}}
	_, err := reconciler.Reconcile(context.TODO(), req)
	require.NoError(t, err, "first reconcile should create the MSA and requeue for the token")
	_, err = reconciler.Reconcile(context.TODO(), req)
	require.NoError(t, err, "second reconcile should run with MSA present but token still pending")

	msa := &auth.ManagedServiceAccount{}
	require.NoError(t, k8sClient.Get(context.TODO(),
		types.NamespacedName{Name: "pending-token-cluster-mtv", Namespace: "pending-token-cluster"}, msa),
		"ManagedServiceAccount must exist so the test can confirm TokenSecretRef stays unset")
	assert.Nil(t, msa.Status.TokenSecretRef,
		"TokenSecretRef must stay unset so Provider creation remains gated")

	_, err = dynClient.Resource(ProvidersGVR).Namespace(MTVIntegrationsNamespace).Get(
		context.TODO(), "pending-token-cluster-mtv", metav1.GetOptions{})
	require.Error(t, err, "Provider must not exist until the MSA token secret is ready")
	assert.True(t, apierrors.IsNotFound(err),
		"Get must fail with NotFound, not an unrelated error")
}

func TestNudgeProviderAfterTokenSync_whenProviderMissing(t *testing.T) {
	scheme := runtime.NewScheme()
	dynClient := fake.NewSimpleDynamicClient(scheme)
	reconciler := &ManagedClusterReconciler{
		DynamicClient: dynClient,
	}
	managedCluster := &clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "missing-provider-cluster"},
	}

	nudged, err := reconciler.nudgeProviderAfterTokenSync(context.TODO(), managedCluster)
	require.NoError(t, err, "missing Provider should be a no-op, not an error")
	assert.False(t, nudged,
		"nudge must report failure to patch so the hub secret nudge marker is not advanced")
}
