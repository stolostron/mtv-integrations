// Copyright (c) 2026 Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package controllers

import (
	"context"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	labelMSAIsManagedServiceAccount = "authentication.open-cluster-management.io/is-managed-serviceaccount"
	labelMSAName                    = "authentication.open-cluster-management.io/managed-serviceaccount-name"
	providerTokenSyncAnnotation     = "mtv-integrations.open-cluster-management.io/last-token-sync"
	// Tracks the MSA token Secret resourceVersion copied into the hub provider secret.
	providerSyncedMSATokenRVAnnotation = "mtv-integrations.open-cluster-management.io/synced-msa-token-resource-version"
	// Matches providerSyncedMSATokenRVAnnotation after a successful Forklift Provider nudge.
	providerNudgedMSATokenRVAnnotation = "mtv-integrations.open-cluster-management.io/nudged-msa-token-resource-version"
	// providerTokenSyncSettingsKey bumps Provider spec so Forklift's ProviderPredicate accepts the update.
	providerTokenSyncSettingsKey = "mtvIntegrationsTokenSyncAt"
	cnvOperatorInstallEnabled    = "true"
)

// msaTokenResyncInterval is shorter than the default 60m MSA token validity so
// steady-state clusters still reconcile if a Secret watch event is missed.
var msaTokenResyncInterval = 30 * time.Minute

// MSATokenSecretCacheLabelSelector limits the manager Secret informer to OCM MSA token secrets.
func MSATokenSecretCacheLabelSelector() labels.Selector {
	return labels.Set{
		labelMSAIsManagedServiceAccount: cnvOperatorInstallEnabled,
	}.AsSelector()
}

func isMTVManagedServiceAccountTokenSecret(secret *corev1.Secret) bool {
	if secret.Labels[labelMSAIsManagedServiceAccount] != cnvOperatorInstallEnabled {
		return false
	}

	msaName := secret.Labels[labelMSAName]
	if msaName == "" {
		msaName = secret.Name
	}
	if !strings.HasSuffix(msaName, "-mtv") {
		return false
	}

	clusterName := strings.TrimSuffix(msaName, "-mtv")
	return secret.Namespace == clusterName
}

func (r *ManagedClusterReconciler) mapMSATokenSecretToManagedCluster(
	_ context.Context,
	obj client.Object,
) []reconcile.Request {
	secret, ok := obj.(*corev1.Secret)
	if !ok || !isMTVManagedServiceAccountTokenSecret(secret) {
		return nil
	}

	msaName := secret.Labels[labelMSAName]
	if msaName == "" {
		msaName = secret.Name
	}
	clusterName := strings.TrimSuffix(msaName, "-mtv")

	return []reconcile.Request{
		{NamespacedName: types.NamespacedName{Name: clusterName}},
	}
}

func msaTokenSecretPredicate() predicate.Predicate {
	return predicate.NewPredicateFuncs(func(obj client.Object) bool {
		secret, ok := obj.(*corev1.Secret)
		if !ok {
			return false
		}
		return isMTVManagedServiceAccountTokenSecret(secret)
	})
}
