// Copyright (c) 2026 Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package utils

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

const (
	labelMSAIsManagedServiceAccount = "authentication.open-cluster-management.io/is-managed-serviceaccount"
	labelMSAName                    = "authentication.open-cluster-management.io/managed-serviceaccount-name"
)

var managedServiceAccountsGVR = schema.GroupVersionResource{
	Group:    "authentication.open-cluster-management.io",
	Version:  "v1beta1",
	Resource: "managedserviceaccounts",
}

// EnsureMSAADummyDeployment ensures a dummy managed-serviceaccount-addon-agent Deployment exists,
// so the controller can discover the MSAA namespace via findMsaaDeploymentNs().
func EnsureMSAADummyDeployment(ctx context.Context, client kubernetes.Interface, namespace string) error {
	_, err := client.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: namespace},
	}, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}

	_, err = client.AppsV1().Deployments(namespace).Create(ctx, &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "managed-serviceaccount-addon-agent",
			Namespace: namespace,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: func(i int32) *int32 { return &i }(1),
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"app": "managed-serviceaccount-addon-agent",
				},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"app": "managed-serviceaccount-addon-agent",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:    "pause",
						Image:   "registry.k8s.io/pause:3.9",
						Command: []string{"sleep", "infinity"},
					}},
				},
			},
		},
	}, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}

	return nil
}

// EnsureMSATokenSecret seeds the hub MSA token Secret and TokenSecretRef when the MSAA
// addon is not running (e2e). This unblocks provider secret sync and Provider creation.
func EnsureMSATokenSecret(
	ctx context.Context,
	client kubernetes.Interface,
	dyn dynamic.Interface,
	clusterName, msaName string,
) error {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      msaName,
			Namespace: clusterName,
			Labels: map[string]string{
				labelMSAIsManagedServiceAccount: "true",
				labelMSAName:                    msaName,
			},
		},
		Data: map[string][]byte{
			"token":  []byte("dummy-token"),
			"ca.crt": []byte("dummy-ca"),
		},
	}

	_, err := client.CoreV1().Secrets(clusterName).Create(ctx, secret, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create MSA token secret %s/%s: %w", clusterName, msaName, err)
	}
	if apierrors.IsAlreadyExists(err) {
		existing, getErr := client.CoreV1().Secrets(clusterName).Get(ctx, msaName, metav1.GetOptions{})
		if getErr != nil {
			return fmt.Errorf("get MSA token secret %s/%s: %w", clusterName, msaName, getErr)
		}
		if existing.Labels[labelMSAIsManagedServiceAccount] != "true" ||
			existing.Labels[labelMSAName] != msaName {
			secret = existing.DeepCopy()
			if secret.Labels == nil {
				secret.Labels = map[string]string{}
			}
			secret.Labels[labelMSAIsManagedServiceAccount] = "true"
			secret.Labels[labelMSAName] = msaName
			if _, updateErr := client.CoreV1().Secrets(clusterName).Update(
				ctx, secret, metav1.UpdateOptions{}); updateErr != nil {
				return fmt.Errorf("update MSA token secret labels %s/%s: %w", clusterName, msaName, updateErr)
			}
		}
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	statusPatch, err := json.Marshal(map[string]interface{}{
		"status": map[string]interface{}{
			"tokenSecretRef": map[string]interface{}{
				"name":                 msaName,
				"lastRefreshTimestamp": now,
			},
		},
	})
	if err != nil {
		return fmt.Errorf("marshal MSA %s/%s status patch: %w", clusterName, msaName, err)
	}

	if _, err = dyn.Resource(managedServiceAccountsGVR).Namespace(clusterName).Patch(
		ctx, msaName, types.MergePatchType, statusPatch, metav1.PatchOptions{}, "status"); err != nil {
		return fmt.Errorf("patch MSA %s/%s tokenSecretRef status: %w", clusterName, msaName, err)
	}
	return nil
}

// MSAExists reports whether the named ManagedServiceAccount exists in the cluster namespace.
func MSAExists(ctx context.Context, dyn dynamic.Interface, clusterName, msaName string) (bool, error) {
	_, err := dyn.Resource(managedServiceAccountsGVR).Namespace(clusterName).Get(ctx, msaName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("get managed service account %s/%s: %w", clusterName, msaName, err)
	}
	return true, nil
}
