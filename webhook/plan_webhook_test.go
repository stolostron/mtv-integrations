// Copyright (c) 2026 Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package webhook

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
)

func TestBindingNamespacesCoverTarget(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		binding  map[string]interface{}
		targetNS string
		want     bool
	}{
		{
			name: "star covers any namespace",
			binding: map[string]interface{}{
				"namespaces": []interface{}{"*"},
			},
			targetNS: "openshift-mtv",
			want:     true,
		},
		{
			name: "explicit namespace match",
			binding: map[string]interface{}{
				"namespaces": []interface{}{"openshift-mtv", "default"},
			},
			targetNS: "openshift-mtv",
			want:     true,
		},
		{
			name: "no match when namespace missing",
			binding: map[string]interface{}{
				"namespaces": []interface{}{"other-ns"},
			},
			targetNS: "openshift-mtv",
			want:     false,
		},
		{
			name:     "missing namespaces field",
			binding:  map[string]interface{}{"cluster": "c1"},
			targetNS: "openshift-mtv",
			want:     false,
		},
		{
			name: "empty namespaces list",
			binding: map[string]interface{}{
				"namespaces": []interface{}{},
			},
			targetNS: "openshift-mtv",
			want:     false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := bindingNamespacesCoverTarget(tc.binding, tc.targetNS)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestUserPermissionCoversTarget(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()

	t.Run("not found returns false without error", func(t *testing.T) {
		t.Parallel()
		client := fake.NewSimpleDynamicClient(scheme)
		ok, err := userPermissionCoversTarget(context.Background(), client, userPermissionManagedClusterAdmin, "c1", "ns1")
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("binding matches cluster and star namespace", func(t *testing.T) {
		t.Parallel()
		up := userPermissionObject(userPermissionManagedClusterAdmin, []map[string]interface{}{
			{
				"cluster":    "c1",
				"namespaces": []interface{}{"*"},
				"scope":      "cluster",
			},
		})
		client := fake.NewSimpleDynamicClient(scheme, up)
		ok, err := userPermissionCoversTarget(context.Background(), client, userPermissionManagedClusterAdmin, "c1", "any-ns")
		require.NoError(t, err)
		assert.True(t, ok)
	})

	t.Run("wrong cluster no match", func(t *testing.T) {
		t.Parallel()
		up := userPermissionObject(userPermissionManagedClusterAdmin, []map[string]interface{}{
			{
				"cluster":    "other",
				"namespaces": []interface{}{"*"},
			},
		})
		client := fake.NewSimpleDynamicClient(scheme, up)
		ok, err := userPermissionCoversTarget(context.Background(), client, userPermissionManagedClusterAdmin, "c1", "ns1")
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("cluster matches but namespace not allowed", func(t *testing.T) {
		t.Parallel()
		up := userPermissionObject(userPermissionManagedClusterAdmin, []map[string]interface{}{
			{
				"cluster":    "c1",
				"namespaces": []interface{}{"other-ns"},
			},
		})
		client := fake.NewSimpleDynamicClient(scheme, up)
		ok, err := userPermissionCoversTarget(context.Background(), client, userPermissionManagedClusterAdmin, "c1", "ns1")
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("no status bindings", func(t *testing.T) {
		t.Parallel()
		up := userPermissionObject(userPermissionManagedClusterAdmin, nil)
		client := fake.NewSimpleDynamicClient(scheme, up)
		ok, err := userPermissionCoversTarget(context.Background(), client, userPermissionManagedClusterAdmin, "c1", "ns1")
		require.NoError(t, err)
		assert.False(t, ok)
	})
}

func TestValidateTargetAccessViaUserPermissions(t *testing.T) {
	// Not parallel on the outer test: t.Setenv is incompatible with t.Parallel on the same *testing.T (Go 1.25+).
	// Empty env matches unset and uses built-in default names in userPermissionLookupNames.
	t.Setenv(envUserPermissionNames, "")
	scheme := runtime.NewScheme()

	t.Run("deny when neither permission grants access", func(t *testing.T) {
		t.Parallel()
		mc := userPermissionObject(userPermissionManagedClusterAdmin, []map[string]interface{}{
			{"cluster": "other", "namespaces": []interface{}{"*"}},
		})
		kv := userPermissionObject(userPermissionKubevirtAdmin, []map[string]interface{}{
			{"cluster": "other2", "namespaces": []interface{}{"*"}},
		})
		client := fake.NewSimpleDynamicClient(scheme, mc, kv)
		ok, err := validateTargetAccessViaUserPermissions(context.Background(), client, "target", "ns1")
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("allow when managedcluster admin matches", func(t *testing.T) {
		t.Parallel()
		mc := userPermissionObject(userPermissionManagedClusterAdmin, []map[string]interface{}{
			{"cluster": "target", "namespaces": []interface{}{"*"}},
		})
		kv := userPermissionObject(userPermissionKubevirtAdmin, []map[string]interface{}{
			{"cluster": "other", "namespaces": []interface{}{"*"}},
		})
		client := fake.NewSimpleDynamicClient(scheme, mc, kv)
		ok, err := validateTargetAccessViaUserPermissions(context.Background(), client, "target", "ns1")
		require.NoError(t, err)
		assert.True(t, ok)
	})

	t.Run("allow when only kubevirt admin matches", func(t *testing.T) {
		t.Parallel()
		mc := userPermissionObject(userPermissionManagedClusterAdmin, []map[string]interface{}{
			{"cluster": "other", "namespaces": []interface{}{"*"}},
		})
		kv := userPermissionObject(userPermissionKubevirtAdmin, []map[string]interface{}{
			{"cluster": "target", "namespaces": []interface{}{"ns1"}},
		})
		client := fake.NewSimpleDynamicClient(scheme, mc, kv)
		ok, err := validateTargetAccessViaUserPermissions(context.Background(), client, "target", "ns1")
		require.NoError(t, err)
		assert.True(t, ok)
	})

	t.Run("allow when managedcluster missing but kubevirt matches", func(t *testing.T) {
		t.Parallel()
		kv := userPermissionObject(userPermissionKubevirtAdmin, []map[string]interface{}{
			{"cluster": "target", "namespaces": []interface{}{"*"}},
		})
		client := fake.NewSimpleDynamicClient(scheme, kv)
		ok, err := validateTargetAccessViaUserPermissions(context.Background(), client, "target", "ns1")
		require.NoError(t, err)
		assert.True(t, ok)
	})

	t.Run("allow when kubevirt missing but managedcluster matches", func(t *testing.T) {
		t.Parallel()
		mc := userPermissionObject(userPermissionManagedClusterAdmin, []map[string]interface{}{
			{"cluster": "target", "namespaces": []interface{}{"*"}},
		})
		client := fake.NewSimpleDynamicClient(scheme, mc)
		ok, err := validateTargetAccessViaUserPermissions(context.Background(), client, "target", "ns1")
		require.NoError(t, err)
		assert.True(t, ok)
	})

	t.Run("allow when only kubevirt edit matches", func(t *testing.T) {
		t.Parallel()
		edit := userPermissionObject(userPermissionKubevirtEdit, []map[string]interface{}{
			{"cluster": "target", "namespaces": []interface{}{"ns1"}},
		})
		client := fake.NewSimpleDynamicClient(scheme, edit)
		ok, err := validateTargetAccessViaUserPermissions(context.Background(), client, "target", "ns1")
		require.NoError(t, err)
		assert.True(t, ok)
	})
}

func TestValidateTargetAccessViaUserPermissions_EnvLookupNames(t *testing.T) {
	// Not parallel: MTV_USERPERMISSION_NAMES is process-global.
	t.Setenv(envUserPermissionNames, "mock-a,mock-b")
	scheme := runtime.NewScheme()
	a := userPermissionObject("mock-a", []map[string]interface{}{
		{"cluster": "other", "namespaces": []interface{}{"*"}},
	})
	b := userPermissionObject("mock-b", []map[string]interface{}{
		{"cluster": "target", "namespaces": []interface{}{"ns1"}},
	})
	client := fake.NewSimpleDynamicClient(scheme, a, b)
	ok, err := validateTargetAccessViaUserPermissions(context.Background(), client, "target", "ns1")
	require.NoError(t, err)
	assert.True(t, ok)
}

func TestRawToPlan(t *testing.T) {
	t.Parallel()
	t.Run("empty raw returns nil nil", func(t *testing.T) {
		t.Parallel()
		p, err := rawToPlan(runtime.RawExtension{})
		require.NoError(t, err)
		assert.Nil(t, p)
	})

	t.Run("valid plan json", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`{
			"apiVersion": "forklift.konveyor.io/v1beta1",
			"kind": "Plan",
			"spec": {
				"targetNamespace": "openshift-mtv",
				"provider": {
					"source": {"name": "src"},
					"destination": {"name": "cluster-mtv"}
				},
				"map": {"network": {}, "storage": {}},
				"vms": []
			}
		}`)
		got, err := rawToPlan(runtime.RawExtension{Raw: raw})
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, "openshift-mtv", got.Spec.TargetNamespace)
		assert.Equal(t, "cluster-mtv", got.Spec.Provider.Destination.Name)
	})

	t.Run("invalid json returns error", func(t *testing.T) {
		t.Parallel()
		_, err := rawToPlan(runtime.RawExtension{Raw: []byte(`{`)})
		require.Error(t, err)
	})
}

// TestImpersonatedConfig_ConcurrentRequestsDoNotRace guards against regressing to a design where
// the admission handler mutates a single shared rest.Config in place. That pattern lets one
// request's Impersonate assignment be clobbered by a concurrent request before it's used,
// causing an authorization check to run under the wrong user's identity. impersonatedConfig
// must instead return an independent copy per call, so concurrent callers can neither observe
// nor overwrite each other's impersonation identity. Run with `-race` to catch any reintroduced
// shared mutable state.
func TestImpersonatedConfig_ConcurrentRequestsDoNotRace(t *testing.T) {
	t.Parallel()
	base := rest.Config{Host: "https://hub.example.com"}

	const n = 50
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			user := fmt.Sprintf("user-%d", i)
			group := fmt.Sprintf("group-%d", i)
			scope := fmt.Sprintf("user:full-%d", i)
			cfg := impersonatedConfig(base, authenticationv1.UserInfo{
				Username: user,
				Groups:   []string{group},
				UID:      fmt.Sprintf("uid-%d", i),
				Extra: map[string]authenticationv1.ExtraValue{
					"scopes.authorization.openshift.io":          {scope},
					"authentication.kubernetes.io/credential-id": {fmt.Sprintf("cred-%d", i)},
				},
			})
			gotScope := cfg.Impersonate.Extra["scopes.authorization.openshift.io"]
			_, gotCredentialID := cfg.Impersonate.Extra["authentication.kubernetes.io/credential-id"]
			switch {
			case cfg.Impersonate.UserName != user:
				errs[i] = fmt.Errorf("goroutine %d: got impersonated user %q, want %q", i, cfg.Impersonate.UserName, user)
			case len(cfg.Impersonate.Groups) != 1 || cfg.Impersonate.Groups[0] != group:
				errs[i] = fmt.Errorf("goroutine %d: got groups %v, want [%q]", i, cfg.Impersonate.Groups, group)
			case cfg.Impersonate.UID != "":
				errs[i] = fmt.Errorf("goroutine %d: got UID %q, want it omitted", i, cfg.Impersonate.UID)
			case len(gotScope) != 1 || gotScope[0] != scope || len(cfg.Impersonate.Extra) != 1:
				errs[i] = fmt.Errorf("goroutine %d: got impersonated extra %v, want scope %q", i, cfg.Impersonate.Extra, scope)
			case gotCredentialID:
				errs[i] = fmt.Errorf("goroutine %d: credential-id must be omitted", i)
			}
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		assert.NoError(t, err, "request %d must retain its own impersonated identity", i)
	}

	// The base config read by every goroutine above must remain untouched: per-request
	// impersonation must never leak back into the value every request reads from.
	assert.Equal(t, rest.ImpersonationConfig{}, base.Impersonate,
		"the shared base configuration must remain unchanged by any per-request impersonation copy")
}

func TestImpersonatedConfig_DropsConstrainedImpersonationUnsupportedIdentityFields(t *testing.T) {
	t.Parallel()
	base := rest.Config{Host: "https://hub.example.com"}

	t.Run("keeps only the OAuth scopes extra", func(t *testing.T) {
		t.Parallel()
		scopes := authenticationv1.ExtraValue{"user:full"}
		cfg := impersonatedConfig(base, authenticationv1.UserInfo{
			Username: "system:admin",
			Groups:   []string{"system:masters", "system:authenticated"},
			UID:      "uid",
			Extra: map[string]authenticationv1.ExtraValue{
				"scopes.authorization.openshift.io":          scopes,
				"authentication.kubernetes.io/credential-id": {"value"},
				"unrelated.example.com/custom":               {"ignored"},
				"":                                           {"ignored"},
				"empty":                                      {},
				"blank":                                      {""},
			},
		})
		assert.Equal(t, "system:admin", cfg.Impersonate.UserName)
		assert.Empty(t, cfg.Impersonate.Groups)
		assert.Empty(t, cfg.Impersonate.UID)
		assert.Equal(t, map[string][]string{
			"scopes.authorization.openshift.io": {"user:full"},
		}, cfg.Impersonate.Extra)
		cfg.Impersonate.Extra["scopes.authorization.openshift.io"][0] = "changed"
		assert.Equal(t, authenticationv1.ExtraValue{"user:full"}, scopes)
	})

	t.Run("omits groups and extras for a service account", func(t *testing.T) {
		t.Parallel()
		cfg := impersonatedConfig(base, authenticationv1.UserInfo{
			Username: "system:serviceaccount:mtv-integrations:cclm-plan-runner",
			Groups:   []string{"system:serviceaccounts:mtv-integrations", "system:authenticated"},
			UID:      "uid",
			Extra: map[string]authenticationv1.ExtraValue{
				"scopes.authorization.openshift.io":          {"user:full"},
				"authentication.kubernetes.io/credential-id": {"value"},
			},
		})
		assert.Equal(t, "system:serviceaccount:mtv-integrations:cclm-plan-runner", cfg.Impersonate.UserName)
		assert.Empty(t, cfg.Impersonate.Groups)
		assert.Empty(t, cfg.Impersonate.UID)
		assert.Empty(t, cfg.Impersonate.Extra)
	})

	t.Run("retains authorization groups that are not reserved", func(t *testing.T) {
		t.Parallel()
		cfg := impersonatedConfig(base, authenticationv1.UserInfo{
			Username: "kube:admin",
			Groups:   []string{"system:cluster-admins", "migration-admins", "system:authenticated"},
		})
		assert.Equal(t, []string{"system:cluster-admins", "migration-admins"}, cfg.Impersonate.Groups)
	})
}

// userPermissionObject builds a cluster-scoped UserPermission unstructured for the fake dynamic client.
func userPermissionObject(name string, bindings []map[string]interface{}) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(userPermissionGVK())
	u.SetName(name)
	if len(bindings) > 0 {
		sl := make([]interface{}, 0, len(bindings))
		for _, b := range bindings {
			sl = append(sl, b)
		}
		_ = unstructured.SetNestedSlice(u.Object, sl, "status", "bindings")
	}
	return u
}

func userPermissionGVK() schema.GroupVersionKind {
	return schema.GroupVersionKind{
		Group:   userPermissionGVR.Group,
		Version: userPermissionGVR.Version,
		Kind:    "UserPermission",
	}
}
