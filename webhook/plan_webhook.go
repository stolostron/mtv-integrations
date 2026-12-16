// Copyright (c) 2026 Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	v1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

const (
	userPermissionManagedClusterAdmin = "managedcluster:admin"
	userPermissionKubevirtAdmin       = "kubevirt.io:admin"
	userPermissionKubevirtEdit        = "kubevirt.io:edit"

	// envUserPermissionNames is optional (e2e/kind): comma-separated UserPermission resource names to GET.
	// Standard Kubernetes rejects ':' in metadata.name,
	// so local e2e uses DNS-safe names via this env; production leaves it unset.
	envUserPermissionNames = "MTV_USERPERMISSION_NAMES"

	// scopesExtraKey holds the OpenShift OAuth scopes that can restrict the
	// impersonated user's authorization. It is the only caller extra forwarded by
	// this webhook; arbitrary extras would each require an exact, pre-granted
	// userextras RBAC resource and could make valid requests fail.
	scopesExtraKey = "scopes.authorization.openshift.io"
)

var userPermissionGVR = schema.GroupVersionResource{
	Group:    "clusterview.open-cluster-management.io",
	Version:  "v1alpha1",
	Resource: "userpermissions",
}

func ValidateWebhook(_ client.Client, config rest.Config) *webhook.Admission {
	return &webhook.Admission{
		Handler: admission.HandlerFunc(func(ctx context.Context, req webhook.AdmissionRequest) webhook.AdmissionResponse {
			log := ctrl.LoggerFrom(ctx).WithValues("operation", req.Operation, "user", req.UserInfo.Username)
			if req.Operation == v1.Create || req.Operation == v1.Update {
				if len(req.Object.Raw) == 0 {
					return webhook.Denied("Request object is empty")
				}

				plan, err := rawToPlan(req.Object)
				if plan == nil || err != nil {
					log.Error(err, "Failed to parse request object into Plan")
					return webhook.Denied("Failed to parse request object into Plan")
				}

				targetNamespace := plan.Spec.TargetNamespace
				destinationName := plan.Spec.Provider.Destination.Name

				if !strings.HasSuffix(destinationName, "-mtv") {
					log.Info("Skipping Plan validation: destination provider does not have MTV-managed suffix",
						"destinationProvider", destinationName)
					return webhook.Allowed("Plan validation skipped: destination provider is not managed by MTV controller")
				}

				clusterName := strings.TrimSuffix(destinationName, "-mtv")

				log = log.WithValues("cluster", clusterName, "namespace", targetNamespace)

				dynamicClient, err := dynamic.NewForConfig(impersonatedConfig(config, req.UserInfo))
				if err != nil {
					log.Error(err, "Failed to initialize dynamic client with impersonation")
					return webhook.Denied("Failed to setup dynamic client")
				}

				valid, err := validateTargetAccessViaUserPermissions(ctx, dynamicClient, clusterName, targetNamespace)
				if err != nil {
					log.Error(err, "Validation failed during access check")
					return webhook.Denied("Authorization check for cluster access failed")
				}

				if !valid {
					return webhook.Denied(fmt.Sprintf("User does not have permission to access "+
						"the target namespace: %s in cluster: %s",
						targetNamespace, clusterName))
				}
			}

			return webhook.Allowed("Plan validation passed")
		}),
	}
}

// impersonatedConfig returns a copy of base with Impersonate set for userInfo.
//
// The Handler is invoked concurrently for every admission request but closes over a single
// shared rest.Config. Mutating that shared value in place (e.g. `config.Impersonate = ...`)
// races across concurrent goroutines: one request's assignment can be overwritten by another's
// before dynamic.NewForConfig snapshots it, letting a request's authorization check run under
// the wrong user's identity. Returning a per-request copy here keeps each request's config
// independent so concurrent requests can never observe or clobber each other's impersonation.
func impersonatedConfig(base rest.Config, userInfo authenticationv1.UserInfo) *rest.Config {
	cfg := base
	cfg.Impersonate = rest.ImpersonationConfig{
		UserName: userInfo.Username,
		Groups:   impersonatableGroups(userInfo.Username, userInfo.Groups),
		Extra:    impersonatableExtra(userInfo.Username, userInfo.Extra),
	}
	return &cfg
}

// impersonatableExtra returns the requester extras the UserPermission check must keep.
//
// Service-account impersonation accepts only the username, so those callers get no extras.
// Only OpenShift OAuth scopes are retained. credential-id does not affect authorization, and
// arbitrary extras cannot be represented by a useful RBAC wildcard: Kubernetes requires an
// exact impersonate grant for userextras/<key>. Keeping an open set would therefore make the
// entire impersonated request fail whenever an ungranted extra is present.
//
// scopes.authorization.openshift.io is needed so the UserPermission GET is authorized with
// the same token scopes as the caller. It is not authorized by constrained user-info
// impersonation, so the ClusterRole grants the legacy impersonate verb on its exact
// userextras resource. Values are copied so the admission request's backing storage is never
// shared with client-go.
func impersonatableExtra(username string, extra map[string]authenticationv1.ExtraValue) map[string][]string {
	if isServiceAccountUsername(username) || len(extra) == 0 {
		return nil
	}

	values, ok := extra[scopesExtraKey]
	if !ok || len(values) == 0 {
		return nil
	}

	out := make(map[string][]string, 1)
	copied := make([]string, 0, len(values))
	for _, value := range values {
		if value != "" {
			copied = append(copied, value)
		}
	}
	if len(copied) == 0 {
		return nil
	}
	out[scopesExtraKey] = copied
	return out
}

// impersonatableGroups returns only the groups needed for authorization and accepted by
// constrained impersonation.
//
// Kubernetes 1.36+ rejects forwarding groups for service-account usernames because a service
// account's group membership is derived by the API server. It also unconditionally rejects
// system:masters. system:authenticated and system:unauthenticated are similarly unnecessary:
// the API server adds the appropriate identity group after validating the impersonated username.
// Dropping these system groups keeps authorization working without granting the webhook broad
// permission to impersonate reserved identities.
//
// Non-system groups are retained because UserPermission bindings can be granted through group
// membership. The slice is copied so the admission request's backing storage is never exposed to
// client-go.
func impersonatableGroups(username string, groups []string) []string {
	if isServiceAccountUsername(username) {
		return nil
	}

	var out []string
	for _, group := range groups {
		switch group {
		case "system:masters", "system:authenticated", "system:unauthenticated", "":
			continue
		}
		out = append(out, group)
	}
	return out
}

func isServiceAccountUsername(username string) bool {
	parts := strings.Split(username, ":")
	return len(parts) == 4 &&
		parts[0] == "system" &&
		parts[1] == "serviceaccount" &&
		parts[2] != "" &&
		parts[3] != ""
}

func rawToPlan(rawExt runtime.RawExtension) (*v1beta1.Plan, error) {
	if len(rawExt.Raw) == 0 {
		return nil, nil
	}

	plan := &v1beta1.Plan{}
	if err := json.Unmarshal(rawExt.Raw, plan); err != nil {
		return nil, err
	}

	return plan, nil
}

// validateTargetAccessViaUserPermissions allows the Plan if any configured UserPermission
// (default: managedcluster:admin, kubevirt.io:admin, kubevirt.io:edit; see MTV_USERPERMISSION_NAMES) has a status
// binding for the target cluster and namespace (namespaces list may contain '*' for all namespaces).
func validateTargetAccessViaUserPermissions(
	ctx context.Context,
	dynamicClient dynamic.Interface,
	targetCluster, targetNamespace string,
) (bool, error) {
	for _, name := range userPermissionLookupNames() {
		ok, err := userPermissionCoversTarget(
			ctx, dynamicClient, name, targetCluster, targetNamespace)
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
	}
	return false, nil
}

func userPermissionLookupNames() []string {
	if s := strings.TrimSpace(os.Getenv(envUserPermissionNames)); s != "" {
		var out []string
		for _, p := range strings.Split(s, ",") {
			p = strings.TrimSpace(p)
			if p != "" {
				out = append(out, p)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return []string{
		userPermissionManagedClusterAdmin,
		userPermissionKubevirtAdmin,
		userPermissionKubevirtEdit,
	}
}

func userPermissionCoversTarget(
	ctx context.Context,
	dynamicClient dynamic.Interface,
	name, targetCluster, targetNamespace string,
) (bool, error) {
	obj, err := dynamicClient.Resource(userPermissionGVR).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("get UserPermission %q: %w", name, err)
	}

	bindings, found, err := unstructured.NestedSlice(obj.Object, "status", "bindings")
	if err != nil || !found {
		return false, nil
	}

	for _, raw := range bindings {
		binding, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		cluster, ok, _ := unstructured.NestedString(binding, "cluster")
		if !ok || cluster != targetCluster {
			continue
		}
		if bindingNamespacesCoverTarget(binding, targetNamespace) {
			return true, nil
		}
	}

	return false, nil
}

func bindingNamespacesCoverTarget(binding map[string]interface{}, targetNamespace string) bool {
	nsList, found, err := unstructured.NestedSlice(binding, "namespaces")
	if err != nil || !found {
		return false
	}
	for _, n := range nsList {
		s, ok := n.(string)
		if !ok {
			continue
		}
		if s == "*" || s == targetNamespace {
			return true
		}
	}
	return false
}
