// Copyright (c) 2026 Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/retry"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	auth "open-cluster-management.io/managed-serviceaccount/apis/authentication/v1beta1"
)

// ManagedClusterReconciler reconciles a ManagedCluster object
type ManagedClusterReconciler struct {
	client.Client
	Scheme           *runtime.Scheme
	DynamicClient    dynamic.Interface
	ManagerNamespace string // hub namespace of the mtv-integrations-manager SA (e.g. open-cluster-management)
}

const (
	ProviderCRDName           = "providers.forklift.konveyor.io"
	cnvOperatorInstallEnabled = "true"
	msaaDeploymentName        = "managed-serviceaccount-addon-agent"
	providerSecretURLKey      = "url"
)

//nolint:revive // Added by kubebuilder
//+kubebuilder:rbac:groups=cluster.open-cluster-management.io,resources=managedclusters,verbs=get;list;watch
//nolint:revive // Added by kubebuilder
//+kubebuilder:rbac:groups=cluster.open-cluster-management.io,resources=managedclusters/status,verbs=get
//nolint:revive // Added by kubebuilder
//+kubebuilder:rbac:groups=cluster.open-cluster-management.io,resources=managedclusters/finalizers,verbs=update
//nolint:revive,lll // Added by kubebuilder
//+kubebuilder:rbac:groups=rbac.open-cluster-management.io,resources=clusterpermissions,verbs=get;list;watch;create;update;patch;delete
//nolint:revive // Added by kubebuilder
//+kubebuilder:rbac:groups=rbac.open-cluster-management.io,resources=clusterpermissions/status,verbs=get;update;patch
//nolint:revive,lll // Added by kubebuilder
//+kubebuilder:rbac:groups=authentication.open-cluster-management.io,resources=managedserviceaccounts,verbs=get;list;watch;create;update;patch;delete
//nolint:revive,lll // Added by kubebuilder
//+kubebuilder:rbac:groups=authentication.open-cluster-management.io,resources=managedserviceaccounts/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch
//nolint:revive,lll // Added by kubebuilder
//+kubebuilder:rbac:groups=view.open-cluster-management.io,resources=managedclusterviews,verbs=create;get;delete

// Reconcile handles the reconciliation of ManagedCluster resources for MTV integration
// Refactored to reduce cognitive complexity from 51 to under 50 for SonarQube compliance
func (r *ManagedClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := log.FromContext(ctx)

	// Early exit if Provider CRD is not established - do not log "Reconciling" in this case
	crdEstablished, err := r.checkProviderCRD(ctx)
	if err != nil {
		log.Error(err, "Failed to check if Provider CRD is established")
		return ctrl.Result{RequeueAfter: 10 * time.Second}, err
	}

	if !crdEstablished {
		log.Info("Provider CRD is not established, skipping reconciliation")
		return ctrl.Result{}, nil // CRD is not established, do not proceed with reconciliation
	}

	// Fetch the ManagedCluster instance
	managedCluster := &clusterv1.ManagedCluster{}
	if err := r.Get(ctx, req.NamespacedName, managedCluster); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Add cleanup before reconcileActiveCluster to avoid unnecessary steps
	if r.shouldCleanupCluster(managedCluster) {
		return ctrl.Result{}, r.cleanupManagedClusterResources(ctx, managedCluster)
	}

	// Handle active cluster lifecycle
	if r.shouldManageCluster(managedCluster) {
		return r.reconcileActiveCluster(ctx, managedCluster)
	}

	// Only log "Reconciling" after we know we will actually proceed
	log.Info("Reconciling ManagedCluster", "name", req.NamespacedName)

	return ctrl.Result{}, nil
}

// Helper methods to reduce cognitive complexity in Reconcile function

// shouldCleanupCluster determines if the cluster should be cleaned up.
// When the cluster is being deleted we always attempt cleanup regardless of
// whether our finalizer is present – a Provider may have been created before
// the finalizer was persisted.
func (r *ManagedClusterReconciler) shouldCleanupCluster(managedCluster *clusterv1.ManagedCluster) bool {
	if managedCluster.GetDeletionTimestamp() != nil {
		return true
	}
	return managedCluster.GetLabels()[LabelCNVOperatorInstall] != cnvOperatorInstallEnabled &&
		controllerutil.ContainsFinalizer(managedCluster, ManagedClusterFinalizer)
}

// shouldManageCluster determines if the cluster should be managed
func (r *ManagedClusterReconciler) shouldManageCluster(managedCluster *clusterv1.ManagedCluster) bool {
	// Must have the CNV label AND must NOT be in the process of deletion.
	// Without the deletion check, a cluster being deleted (without our finalizer yet)
	// would fall through here and we'd try to add a finalizer — which Kubernetes forbids
	// on objects that already have a deletionTimestamp.
	return managedCluster.GetDeletionTimestamp() == nil &&
		managedCluster.GetLabels()[LabelCNVOperatorInstall] == cnvOperatorInstallEnabled
}

// reconcileActiveCluster handles the complete lifecycle for active MTV clusters
func (r *ManagedClusterReconciler) reconcileActiveCluster(
	ctx context.Context,
	managedCluster *clusterv1.ManagedCluster,
) (ctrl.Result, error) {
	managedClusterMTV := managedClusterMTVName(managedCluster.GetName())

	// Ensure finalizer is present - if it wasn't there, we need to requeue
	finalizerWasAdded := !controllerutil.ContainsFinalizer(managedCluster, ManagedClusterFinalizer)
	if err := r.ensureFinalizerAndNamespace(ctx, managedCluster); err != nil {
		return ctrl.Result{}, err
	}

	// If finalizer was just added, requeue to ensure it's processed
	if finalizerWasAdded {
		return ctrl.Result{}, nil // Requeue to ensure the finalizer is added
	}

	// Handle ManagedServiceAccount lifecycle
	managedServiceAccount, result, err := r.handleManagedServiceAccount(ctx, managedCluster, managedClusterMTV)
	if err != nil || result.RequeueAfter > 0 {
		return result, err
	}

	// Reconcile cluster permissions
	if err := r.reconcileClusterPermissions(ctx, managedCluster); err != nil {
		return ctrl.Result{}, err
	}

	// Handle provider secrets synchronization
	tokenUpdated, msaTokenSecret, secretPending, err := r.handleProviderSecrets(
		ctx, managedCluster, managedServiceAccount, managedClusterMTV)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Create the Forklift Provider only after the MSA token Secret is available.
	if !secretPending {
		if err := r.reconcileProviderResources(ctx, managedCluster); err != nil {
			return ctrl.Result{}, err
		}
	}

	nudgePending, err := r.providerNudgePending(ctx, managedClusterMTV)
	if err != nil {
		return ctrl.Result{}, err
	}

	if tokenUpdated || nudgePending {
		if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			return r.nudgeProviderAfterTokenSync(ctx, managedCluster)
		}); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.markProviderNudgeComplete(ctx, managedClusterMTV, msaTokenSecret); err != nil {
			return ctrl.Result{}, err
		}
	}

	if secretPending {
		return ctrl.Result{RequeueAfter: TokenWaitDuration}, nil
	}

	return ctrl.Result{RequeueAfter: msaTokenResyncInterval}, nil
}

// ensureFinalizerAndNamespace ensures finalizer is present and MTV namespace exists
func (r *ManagedClusterReconciler) ensureFinalizerAndNamespace(
	ctx context.Context,
	managedCluster *clusterv1.ManagedCluster,
) error {
	if controllerutil.ContainsFinalizer(managedCluster, ManagedClusterFinalizer) {
		return nil
	}

	log := log.FromContext(ctx)
	log.Info("Adding finalizer and ensuring MTV namespace")

	original := managedCluster.DeepCopy()
	controllerutil.AddFinalizer(managedCluster, ManagedClusterFinalizer)

	log.Info("Create the " + MTVIntegrationsNamespace + " namespace")
	MTVNamespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: MTVIntegrationsNamespace}}
	if err := r.Create(ctx, MTVNamespace); err != nil && !errors.IsAlreadyExists(err) {
		return err
	}

	return r.Patch(ctx, managedCluster, client.MergeFrom(original))
}

// handleManagedServiceAccount manages the ManagedServiceAccount lifecycle
func (r *ManagedClusterReconciler) handleManagedServiceAccount(
	ctx context.Context,
	managedCluster *clusterv1.ManagedCluster,
	managedClusterMTV string,
) (*auth.ManagedServiceAccount, ctrl.Result, error) {
	log := log.FromContext(ctx)
	managedClusterNamespace := managedCluster.Name

	managedServiceAccount := &auth.ManagedServiceAccount{}
	err := r.Get(ctx,
		types.NamespacedName{Name: managedClusterMTV, Namespace: managedClusterNamespace},
		managedServiceAccount)

	if errors.IsNotFound(err) {
		return r.createManagedServiceAccount(ctx, managedCluster,
			managedClusterMTV, managedClusterNamespace)
	} else if err != nil {
		log.Error(err, "Failed to retrieve ManagedServiceAccount")
		return nil, ctrl.Result{}, err
	}

	return managedServiceAccount, ctrl.Result{}, nil
}

// createManagedServiceAccount creates a new ManagedServiceAccount
func (r *ManagedClusterReconciler) createManagedServiceAccount(
	ctx context.Context,
	managedCluster *clusterv1.ManagedCluster,
	managedClusterMTV, managedClusterNamespace string,
) (*auth.ManagedServiceAccount, ctrl.Result, error) {
	log := log.FromContext(ctx)
	log.Info("ManagedServiceAccount not found, creating new one")

	managedServiceAccount := &auth.ManagedServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      managedClusterMTV,
			Namespace: managedClusterNamespace,
		},
		Spec: auth.ManagedServiceAccountSpec{
			Rotation: auth.ManagedServiceAccountRotation{
				Enabled:  true,
				Validity: metav1.Duration{Duration: time.Minute * 60},
			},
		},
	}

	if err := controllerutil.SetControllerReference(
		managedCluster, managedServiceAccount, r.Scheme,
		controllerutil.WithBlockOwnerDeletion(false)); err != nil {
		log.Error(err, "Failed to set ManagedServiceAccount owner reference to ManagedCluster")
		return nil, ctrl.Result{}, err
	}

	if err := r.Create(ctx, managedServiceAccount, &client.CreateOptions{}); err != nil {
		log.Error(err, "Failed to create ManagedServiceAccount")
		return nil, ctrl.Result{}, err
	}

	log.Info("Created successfully", "ManagedServiceAccount", managedServiceAccount.Name,
		"namespace", managedClusterNamespace)
	return managedServiceAccount, ctrl.Result{RequeueAfter: TokenWaitDuration}, nil
}

// reconcileClusterPermissions handles cluster permission reconciliation
func (r *ManagedClusterReconciler) reconcileClusterPermissions(
	ctx context.Context,
	managedCluster *clusterv1.ManagedCluster,
) error {
	log := log.FromContext(ctx)

	msaaNamespace, err := r.findMsaaDeploymentNs(ctx)
	if err != nil || msaaNamespace == "" {
		log.Error(err, "Failed to find the namespace where the managed-serviceaccount-addon-agent deployment runs")
		return err
	}

	// MTV provider permission: grants the per-cluster MSA the cluster-admin role on the spoke.
	if err := r.reconcileResource(ctx, ClusterPermissionsGVR,
		managedClusterMTVName(managedCluster.Name), managedCluster.Name,
		clusterPermissionPayload(managedCluster, msaaNamespace)); err != nil {
		log.Error(err, "Failed to reconcile MTV ClusterPermission")
		return err
	}

	if r.ManagerNamespace != "" && managedCluster.Labels[LabelCNVOperatorInstall] == cnvOperatorInstallEnabled {
		if err := r.reconcileResource(ctx, ClusterPermissionsGVR,
			managedCluster.Name+"-mtv-advisor", managedCluster.Name,
			advisorClusterPermissionPayload(managedCluster, r.ManagerNamespace)); err != nil {
			log.Error(err, "Failed to reconcile advisor ClusterPermission")
			return err
		}
	}
	return nil
}

// findMsaaDeploymentNs finds the namespace where the managed-serviceaccount-addon-agent deployment runs
func (r *ManagedClusterReconciler) findMsaaDeploymentNs(ctx context.Context) (string, error) {
	var depList appsv1.DeploymentList
	if err := r.List(ctx, &depList); err != nil {
		return "", err
	}

	for _, d := range depList.Items {
		if d.Name == msaaDeploymentName {
			return d.Namespace, nil
		}
	}

	return "", errors.NewNotFound(
		schema.GroupResource{Group: "apps", Resource: "deployments"},
		msaaDeploymentName,
	)
}

// handleProviderSecrets manages provider secret synchronization
func (r *ManagedClusterReconciler) handleProviderSecrets(
	ctx context.Context,
	managedCluster *clusterv1.ManagedCluster,
	managedServiceAccount *auth.ManagedServiceAccount,
	managedClusterMTV string,
) (tokenUpdated bool, msaTokenSecret *corev1.Secret, secretPending bool, err error) {
	log := log.FromContext(ctx)
	managedClusterNamespace := managedCluster.Name

	// Check if token secret is ready
	if managedServiceAccount.Status.TokenSecretRef == nil ||
		managedServiceAccount.Status.TokenSecretRef.Name == "" {
		log.Info("ManagedServiceAccount secret is not ready")
		return false, nil, true, nil
	}

	// Get source secret from ManagedServiceAccount using correct secret name from TokenSecretRef
	ogSecret := &corev1.Secret{}
	namespacedName := types.NamespacedName{
		Name:      managedServiceAccount.Status.TokenSecretRef.Name, // Use actual token secret name
		Namespace: managedClusterNamespace,
	}

	if err := r.Get(ctx, namespacedName, ogSecret); err != nil {
		log.Error(err, "Failed to retrieve ManagedServiceAccount secret")
		return false, nil, false, err
	}

	// Create or update provider secret
	updated, syncErr := r.syncProviderSecret(ctx, managedCluster, ogSecret, managedClusterMTV)
	return updated, ogSecret, false, syncErr
}

// syncProviderSecret synchronizes the provider secret with ManagedServiceAccount data
func (r *ManagedClusterReconciler) syncProviderSecret(
	ctx context.Context,
	managedCluster *clusterv1.ManagedCluster,
	sourceSecret *corev1.Secret,
	managedClusterMTV string,
) (bool, error) {
	log := log.FromContext(ctx)

	// Safely get the URL from ManagedClusterClientConfigs
	var clusterURL string
	if len(managedCluster.Spec.ManagedClusterClientConfigs) > 0 {
		clusterURL = managedCluster.Spec.ManagedClusterClientConfigs[0].URL
	}

	providerSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      managedClusterMTV,
			Namespace: MTVIntegrationsNamespace,
			Labels: map[string]string{
				"createdForProviderType": "openshift",
				"createdForResourceType": "providers",
			},
		},
		Data: map[string][]byte{
			"insecureSkipVerify": []byte("false"),
			providerSecretURLKey: []byte(clusterURL),
		},
	}

	// Check if secret needs updating
	namespacedName := types.NamespacedName{
		Name:      managedClusterMTV,
		Namespace: MTVIntegrationsNamespace,
	}

	if err := r.Get(ctx, namespacedName, providerSecret); err != nil &&
		!errors.IsNotFound(err) {
		log.Error(err, "Failed to retrieve Provider secret")
		return false, err
	}

	// Update secret if data has changed
	if r.secretNeedsUpdate(providerSecret, sourceSecret) {
		return true, r.updateProviderSecret(ctx, providerSecret, sourceSecret)
	}

	return false, nil
}

// secretNeedsUpdate checks if the provider secret needs to be updated.
// Token is always kept in sync with the ManagedServiceAccount secret. cacert is
// updated when the MSA CA is missing from the bundle, or when cacert has junk
// that TLS/Forklift would not use. Extra custom CA PEMs that parse as x509 are
// not treated as drift.
func (r *ManagedClusterReconciler) secretNeedsUpdate(
	providerSecret, sourceSecret *corev1.Secret,
) bool {
	var currentCA, currentToken []byte
	if providerSecret.Data != nil {
		currentCA = providerSecret.Data["cacert"]
		currentToken = providerSecret.Data["token"]
	}
	mergedCA := mergeCACert(currentCA, sourceSecret.Data["ca.crt"])
	return !bytes.Equal(currentCA, mergedCA) ||
		!bytes.Equal(currentToken, sourceSecret.Data["token"])
}

// updateProviderSecret updates the provider secret with new data
func (r *ManagedClusterReconciler) updateProviderSecret(
	ctx context.Context,
	providerSecret, sourceSecret *corev1.Secret,
) error {
	log := log.FromContext(ctx)
	log.Info("Adding provider details to secret", "secret", providerSecret.Name,
		"namespace", MTVIntegrationsNamespace)

	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, providerSecret, func() error {
		if providerSecret.Data == nil {
			providerSecret.Data = map[string][]byte{}
		}
		providerSecret.Data["cacert"] = mergeCACert(
			providerSecret.Data["cacert"], sourceSecret.Data["ca.crt"])
		providerSecret.Data["token"] = sourceSecret.Data["token"]
		if providerSecret.Annotations == nil {
			providerSecret.Annotations = map[string]string{}
		}
		providerSecret.Annotations[providerSyncedMSATokenRVAnnotation] = sourceSecret.ResourceVersion
		return nil
	})

	if err != nil {
		log.Error(err, "Failed to create or patch", "secret", providerSecret.Name,
			"namespace", MTVIntegrationsNamespace)
		return err
	}

	log.Info("Created or Patched successfully", "secret", providerSecret.Name,
		"namespace", MTVIntegrationsNamespace)
	return nil
}

func (r *ManagedClusterReconciler) providerNudgePending(
	ctx context.Context,
	managedClusterMTV string,
) (bool, error) {
	providerSecret := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{
		Name: managedClusterMTV, Namespace: MTVIntegrationsNamespace,
	}, providerSecret)
	if errors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("get provider secret %s: %w", managedClusterMTV, err)
	}
	if providerSecret.Annotations == nil {
		return false, nil
	}
	synced := providerSecret.Annotations[providerSyncedMSATokenRVAnnotation]
	nudged := providerSecret.Annotations[providerNudgedMSATokenRVAnnotation]
	return synced != "" && synced != nudged, nil
}

func (r *ManagedClusterReconciler) markProviderNudgeComplete(
	ctx context.Context,
	managedClusterMTV string,
	msaTokenSecret *corev1.Secret,
) error {
	providerSecret := &corev1.Secret{}
	namespacedName := types.NamespacedName{
		Name: managedClusterMTV, Namespace: MTVIntegrationsNamespace,
	}
	if err := r.Get(ctx, namespacedName, providerSecret); err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get provider secret %s: %w", managedClusterMTV, err)
	}

	syncedRV := ""
	if providerSecret.Annotations != nil {
		syncedRV = providerSecret.Annotations[providerSyncedMSATokenRVAnnotation]
	}
	if syncedRV == "" && msaTokenSecret != nil {
		syncedRV = msaTokenSecret.ResourceVersion
	}
	if syncedRV == "" {
		return nil
	}

	original := providerSecret.DeepCopy()
	if providerSecret.Annotations == nil {
		providerSecret.Annotations = map[string]string{}
	}
	providerSecret.Annotations[providerNudgedMSATokenRVAnnotation] = syncedRV
	if err := r.Patch(ctx, providerSecret, client.MergeFrom(original)); err != nil {
		return fmt.Errorf("patch provider secret %s nudge marker: %w", managedClusterMTV, err)
	}
	return nil
}

// nudgeProviderAfterTokenSync patches the Forklift Provider so validation runs again
// after the hub provider secret receives a rotated MSA token.
func (r *ManagedClusterReconciler) nudgeProviderAfterTokenSync(
	ctx context.Context,
	managedCluster *clusterv1.ManagedCluster,
) error {
	providerName := managedClusterMTVName(managedCluster.GetName())
	provider, err := r.DynamicClient.Resource(ProvidersGVR).
		Namespace(MTVIntegrationsNamespace).
		Get(ctx, providerName, metav1.GetOptions{})
	if errors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get provider %s: %w", providerName, err)
	}

	syncAt := time.Now().UTC().Format(time.RFC3339Nano)
	settings := map[string]string{}
	if existing, found, nestedErr := unstructured.NestedStringMap(provider.Object, "spec", "settings"); nestedErr != nil {
		return fmt.Errorf("read provider %s settings: %w", providerName, nestedErr)
	} else if found {
		settings = existing
	}
	settings[providerTokenSyncSettingsKey] = syncAt

	patch := map[string]interface{}{
		"metadata": map[string]interface{}{
			"annotations": map[string]interface{}{
				providerTokenSyncAnnotation: syncAt,
			},
		},
		"spec": map[string]interface{}{
			"settings": settings,
		},
	}
	patchBytes, err := json.Marshal(patch)
	if err != nil {
		return fmt.Errorf("marshal provider %s nudge patch: %w", providerName, err)
	}

	_, err = r.DynamicClient.Resource(ProvidersGVR).
		Namespace(MTVIntegrationsNamespace).
		Patch(ctx, providerName, types.MergePatchType, patchBytes, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("patch provider %s token-sync: %w", providerName, err)
	}
	return nil
}

// reconcileProviderResources handles provider resource reconciliation
func (r *ManagedClusterReconciler) reconcileProviderResources(
	ctx context.Context,
	managedCluster *clusterv1.ManagedCluster,
) error {
	if err := r.reconcileResource(ctx, ProvidersGVR, managedClusterMTVName(managedCluster.Name),
		MTVIntegrationsNamespace, providerPayload(managedCluster)); err != nil {
		log := log.FromContext(ctx)
		log.Error(err, "Failed to reconcile Provider")
		return err
	}
	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ManagedClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	log := mgr.GetLogger().WithName("controllers.ManagedClusterReconciler.SetupWithManager")
	log.Info("Initializing ManagedCluster controller setup")

	return ctrl.NewControllerManagedBy(mgr).
		For(&clusterv1.ManagedCluster{}).
		Owns(&auth.ManagedServiceAccount{}). // Watch ManagedServiceAccounts owned by ManagedClusters
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.mapMSATokenSecretToManagedCluster),
			builder.WithPredicates(msaTokenSecretPredicate()),
		).
		Watches(
			// Watch the Provider CRD
			&apiextensionsv1.CustomResourceDefinition{},
			handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
				// Only react to the specific Provider CRD
				if obj.GetName() != ProviderCRDName {
					return nil
				}
				// List all ManagedClusters and enqueue a reconcile for each
				var reqs []reconcile.Request
				var mcList clusterv1.ManagedClusterList
				if err := r.List(ctx, &mcList); err != nil {
					log.Error(err, "Failed to list ManagedClusters on Provider CRD event")
					return nil
				}
				for _, mc := range mcList.Items {
					reqs = append(reqs, reconcile.Request{
						NamespacedName: types.NamespacedName{
							Name:      mc.Name,
							Namespace: mc.Namespace, // Namespace is empty for ManagedCluster
						},
					})
				}
				return reqs
			}),
		).Complete(r)
}

func (r *ManagedClusterReconciler) reconcileResource(
	ctx context.Context,
	gvr schema.GroupVersionResource,
	resourceName string,
	namespace string,
	payload map[string]interface{},
) error {
	log := log.FromContext(ctx)
	resourceKind := gvr.Resource
	_, err := r.DynamicClient.Resource(gvr).Namespace(namespace).Get(
		ctx,
		resourceName,
		metav1.GetOptions{})
	if errors.IsNotFound(err) {
		log.Info("Create "+resourceKind, "name", resourceName, "namespace", namespace)

		payloadJSON, err := json.Marshal(payload)
		if err != nil {
			log.Error(err, "Failed to marshal "+resourceKind+" JSON")
			return err
		}

		unstructuredPayload := &unstructured.Unstructured{}
		err = json.Unmarshal(payloadJSON, unstructuredPayload)
		if err != nil {
			log.Error(err, "Failed to unmarshal "+resourceKind+" JSON to unstructured")
			return err
		}

		_, err = r.DynamicClient.Resource(gvr).Namespace(namespace).Create(
			ctx, unstructuredPayload, metav1.CreateOptions{})
		if err != nil {
			log.Error(err, "Failed to create resource", "kind", resourceKind, "name", resourceName, "namespace", namespace)
			return err
		}
		log.Info("Created successfully", "kind", resourceKind, "name", resourceName, "namespace", namespace)
	} else if err != nil {
		return err
	}
	return nil
}

func deleteResource(
	ctx context.Context,
	dynamicClient dynamic.Interface,
	gvr schema.GroupVersionResource,
	resourceName string,
	namespace string,
) error {
	log := log.FromContext(ctx)
	resourceKind := gvr.Resource

	err := dynamicClient.Resource(gvr).Namespace(namespace).Delete(ctx,
		resourceName, metav1.DeleteOptions{})
	if err != nil {
		if errors.IsNotFound(err) {
			log.Info("Resource not found, nothing to delete", "kind", resourceKind,
				"name", resourceName, "namespace", namespace)
			return nil
		}
		log.Error(err, "Failed to delete "+resourceKind, "name", resourceName)
		return err
	}
	log.Info("Deleted successfully", "kind", resourceKind, "name", resourceName, "namespace", namespace)
	return nil
}

func (r *ManagedClusterReconciler) cleanupManagedClusterResources(ctx context.Context,
	managedCluster *clusterv1.ManagedCluster,
) error {
	log := log.FromContext(ctx)
	log.Info("The ManagedCluster is no longer labeled for CNV operator installation, cleaning up resources")
	managedClusterName := managedCluster.GetName()
	mtvName := managedClusterMTVName(managedClusterName)
	// Delete the following resources if they exist:
	//  * ClusterPermission (MTV provider)
	//  * ClusterPermission (advisor Search API impersonation)
	//  * ManagedServiceAccount
	//  * Provider secret
	//  * Provider
	if err := deleteResource(ctx,
		r.DynamicClient,
		ClusterPermissionsGVR,
		mtvName,
		managedClusterName); err != nil {
		return err
	}
	if err := deleteResource(ctx,
		r.DynamicClient,
		ClusterPermissionsGVR,
		managedClusterName+"-mtv-advisor",
		managedClusterName); err != nil {
		return err
	}
	if err := deleteResource(ctx,
		r.DynamicClient,
		ManagedServiceAccountsGVR,
		mtvName,
		managedClusterName); err != nil {
		return err
	}
	if err := deleteResource(ctx,
		r.DynamicClient,
		ProviderSecretGVR,
		mtvName,
		MTVIntegrationsNamespace); err != nil {
		return err
	}

	if err := deleteResource(ctx,
		r.DynamicClient,
		ProvidersGVR,
		mtvName,
		MTVIntegrationsNamespace); err != nil {
		return err
	}
	original := managedCluster.DeepCopy()
	if !controllerutil.RemoveFinalizer(managedCluster, ManagedClusterFinalizer) {
		log.Info("Finalizer not found, nothing to remove")
	} else {
		patch := client.MergeFrom(original)
		if err := r.Patch(ctx, managedCluster, patch); err != nil {
			return err
		}
		log.Info("Finalizer removed")
	}
	return nil
}

func managedClusterMTVName(name string) string {
	return name + "-mtv"
}

func (r *ManagedClusterReconciler) checkProviderCRD(ctx context.Context) (bool, error) {
	// Check if the Provider CRD is established
	crd := &apiextensionsv1.CustomResourceDefinition{}
	err := r.Get(ctx, types.NamespacedName{Name: ProviderCRDName}, crd)
	if err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}

	isEstablished := false
	for _, cond := range crd.Status.Conditions {
		if cond.Type == apiextensionsv1.Established && cond.Status == apiextensionsv1.ConditionTrue {
			isEstablished = true
			break
		}
	}

	if isEstablished {
		return true, nil // CRD exists but is not established
	}

	return false, nil
}
