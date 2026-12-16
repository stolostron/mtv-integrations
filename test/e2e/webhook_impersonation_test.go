// Copyright (c) 2026 Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package e2e

import (
	"context"
	"fmt"
	"os"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo tests conventionally use dot imports.
	. "github.com/onsi/gomega"    //nolint:revive // Gomega assertions are used pervasively in this file.
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/yaml"

	"github.com/stolostron/mtv-integrations/test/utils"
)

var _ = Describe("Webhook impersonation extras", Label("webhook", "webhook-impersonation"), Ordered, func() {
	const (
		userPermissionsPath = "../resources/webhook/userpermissions.yaml"
		planManaged1Path    = "../resources/webhook/plan_managed1.yaml"
		ns                  = "openshift-mtv"
	)

	var (
		planGVR = schema.GroupVersionResource{
			Group:    "forklift.konveyor.io",
			Version:  "v1beta1",
			Resource: "plans",
		}

		userPermissionGVR = schema.GroupVersionResource{
			Group:    "clusterview.open-cluster-management.io",
			Version:  "v1alpha1",
			Resource: "userpermissions",
		}

		targetCluster    string
		impersonatedUser string

		createdNamespace bool

		originalUserPermissionNames *string

		controllerUserPermissionNames func(context.Context) *string
	)

	BeforeAll(func() {
		ctx := GinkgoT().Context()

		originalUserPermissionNames = controllerUserPermissionNames(ctx)

		By("Creating the Plan namespace")
		_, err := clientHubAdmin.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			_, createErr := clientHubAdmin.CoreV1().Namespaces().Create(
				ctx,
				&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}},
				metav1.CreateOptions{},
			)
			Expect(createErr).NotTo(HaveOccurred(), "failed to create namespace %s", ns)
			createdNamespace = true
		} else {
			Expect(err).NotTo(HaveOccurred(), "failed to check namespace %s", ns)
		}

		By("Selecting a UserPermission resource for the current environment")
		clusterAdminConfig := *restConfigAdmin
		clusterAdminConfig.Impersonate = rest.ImpersonationConfig{UserName: "e2e-cluster-admin-cluster"}
		clusterAdminClient, clientErr := dynamic.NewForConfig(&clusterAdminConfig)
		Expect(clientErr).NotTo(HaveOccurred(), "failed to create the cluster-admin dynamic client")

		obj, getErr := clusterAdminClient.Resource(userPermissionGVR).Get(ctx, "managedcluster:admin", metav1.GetOptions{})
		if getErr == nil {
			bindings, found, nestedErr := unstructured.NestedSlice(obj.Object, "status", "bindings")
			Expect(nestedErr).NotTo(HaveOccurred(), "failed to read the existing UserPermission bindings")
			Expect(found).To(BeTrue(), "the existing UserPermission should expose bindings")
			Expect(bindings).NotTo(BeEmpty(), "the existing UserPermission should expose at least one binding")

			binding, ok := bindings[0].(map[string]interface{})
			Expect(ok).To(BeTrue(), "the UserPermission binding should be an object")
			cluster, ok := binding["cluster"].(string)
			Expect(ok).To(BeTrue(), "the UserPermission binding should expose a cluster name")
			Expect(cluster).NotTo(BeEmpty(), "the UserPermission binding cluster should not be empty")
			targetCluster = cluster
			impersonatedUser = "e2e-cluster-admin-cluster"

			utils.Kubectl(
				"set",
				"env",
				"deployment/mtv-integrations-controller",
				"-n",
				"open-cluster-management",
				"MTV_USERPERMISSION_NAMES=managedcluster:admin",
				"--overwrite",
			)
		} else if apierrors.IsNotFound(getErr) || apierrors.IsForbidden(getErr) {
			targetCluster = "managed1"
			impersonatedUser = "user1"

			By("Applying the DNS-safe UserPermission fixtures")
			utils.Kubectl("apply", "-f", userPermissionsPath)
			utils.Kubectl(
				"set",
				"env",
				"deployment/mtv-integrations-controller",
				"-n",
				"open-cluster-management",
				"MTV_USERPERMISSION_NAMES=managedcluster-admin,kubevirt-io-admin",
				"--overwrite",
			)
		} else {
			Expect(getErr).NotTo(HaveOccurred(), "unexpected error checking the cluster-provided UserPermission")
		}

		By("Waiting for the MTV webhook deployment to use the selected UserPermission names")
		utils.Kubectl(
			"rollout",
			"status",
			"deployment/mtv-integrations-controller",
			"-n",
			"open-cluster-management",
			"--timeout=120s",
		)
	})

	AfterAll(func() {
		By("Cleaning up the Plan fixtures")
		utils.Kubectl("delete", "plan", "test-plan-impersonation-scope", "-n", ns, "--ignore-not-found")
		utils.Kubectl("delete", "plan", "test-plan-impersonation-extra", "-n", ns, "--ignore-not-found")
		if targetCluster == "managed1" {
			utils.Kubectl("delete", "-f", userPermissionsPath, "--ignore-not-found")
		}
		if createdNamespace {
			utils.Kubectl("delete", "ns", ns, "--ignore-not-found")
		}

		By("Restoring the controller UserPermission environment")
		if originalUserPermissionNames == nil {
			utils.Kubectl(
				"set",
				"env",
				"deployment/mtv-integrations-controller",
				"-n",
				"open-cluster-management",
				"MTV_USERPERMISSION_NAMES-",
				"--overwrite",
			)
		} else {
			utils.Kubectl(
				"set",
				"env",
				"deployment/mtv-integrations-controller",
				"-n",
				"open-cluster-management",
				fmt.Sprintf("MTV_USERPERMISSION_NAMES=%s", *originalUserPermissionNames),
				"--overwrite",
			)
		}
		utils.Kubectl(
			"rollout",
			"status",
			"deployment/mtv-integrations-controller",
			"-n",
			"open-cluster-management",
			"--timeout=120s",
		)
	})

	controllerUserPermissionNames = func(ctx context.Context) *string {
		deployment, err := clientHubAdmin.AppsV1().Deployments("open-cluster-management").
			Get(ctx, "mtv-integrations-controller", metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred(), "failed to get the MTV controller deployment")

		for _, container := range deployment.Spec.Template.Spec.Containers {
			for _, env := range container.Env {
				if env.Name == "MTV_USERPERMISSION_NAMES" {
					value := env.Value
					return &value
				}
			}
		}

		return nil
	}

	loadPlan := func(path, name string) *unstructured.Unstructured {
		data, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred(), "failed to read Plan fixture %s", path)

		plan := &unstructured.Unstructured{}
		Expect(yaml.Unmarshal(data, &plan.Object)).To(Succeed(), "failed to parse Plan fixture %s", path)
		plan.SetName(name)
		Expect(unstructured.SetNestedField(
			plan.Object,
			fmt.Sprintf("%s-mtv", targetCluster),
			"spec",
			"provider",
			"destination",
			"name",
		)).To(Succeed(), "failed to set the Plan destination provider")

		return plan
	}

	impersonatedDynamicClient := func(extra map[string][]string) dynamic.Interface {
		cfg := *restConfigAdmin
		cfg.Impersonate = rest.ImpersonationConfig{
			UserName: impersonatedUser,
			Extra:    extra,
		}

		client, err := dynamic.NewForConfig(&cfg)
		Expect(err).NotTo(HaveOccurred(), "failed to create impersonated dynamic client")

		return client
	}

	createPlan := func(client dynamic.Interface, plan *unstructured.Unstructured) {
		_, err := client.Resource(planGVR).Namespace(ns).Create(
			GinkgoT().Context(),
			plan,
			metav1.CreateOptions{},
		)
		Expect(err).NotTo(HaveOccurred(), "Plan creation should pass the impersonation-aware webhook")
	}

	It("allows a Plan when impersonation preserves the OpenShift OAuth scope extra", func() {
		client := impersonatedDynamicClient(map[string][]string{
			"scopes.authorization.openshift.io": {"user:full"},
		})

		plan := loadPlan(planManaged1Path, "test-plan-impersonation-scope")
		createPlan(client, plan)
	})

	It("drops an unrelated impersonation extra instead of forwarding it", func() {
		client := impersonatedDynamicClient(map[string][]string{
			"scopes.authorization.openshift.io": {"user:full"},
			"unrelated.example.com/custom":      {"ignored"},
		})

		plan := loadPlan(planManaged1Path, "test-plan-impersonation-extra")
		createPlan(client, plan)
	})
})
