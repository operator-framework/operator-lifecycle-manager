package e2e

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/operator-framework/operator-lifecycle-manager/pkg/controller/registry"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"

	operatorsv1 "github.com/operator-framework/api/pkg/operators/v1"
	operatorsv1alpha1 "github.com/operator-framework/api/pkg/operators/v1alpha1"
	"github.com/operator-framework/operator-lifecycle-manager/pkg/api/client/clientset/versioned"
	operatorsscheme "github.com/operator-framework/operator-lifecycle-manager/pkg/api/client/clientset/versioned/scheme"
	"github.com/operator-framework/operator-lifecycle-manager/test/e2e/ctx"
	"github.com/operator-framework/operator-registry/v2/alpha/declcfg"
)

//go:embed testdata/fail-forward
var testData embed.FS

func loadData(versions ...string) ([]registry.PackageManifest, []operatorsv1alpha1.ClusterServiceVersion, error) {
	var packageManifests []registry.PackageManifest
	var clusterServiceVersions []operatorsv1alpha1.ClusterServiceVersion
	for _, version := range versions {
		packageManifest, err := loadPackageManifest(version)
		if err != nil {
			return nil, nil, err
		}
		packageManifests = append(packageManifests, *packageManifest)

		clusterServiceVersion, err := loadClusterServiceVersion(version)
		if err != nil {
			return nil, nil, err
		}
		clusterServiceVersions = append(clusterServiceVersions, *clusterServiceVersion)
	}

	return packageManifests, clusterServiceVersions, nil
}

func loadPackageManifest(version string) (*registry.PackageManifest, error) {
	raw, err := testData.ReadFile(filepath.Join("testdata", "fail-forward", version, "packagemanifest.yaml"))
	if err != nil {
		return nil, err
	}

	var packageManifest registry.PackageManifest
	if err := yaml.Unmarshal(raw, &packageManifest); err != nil {
		return nil, err
	}

	return &packageManifest, nil
}

func loadClusterServiceVersion(version string) (*operatorsv1alpha1.ClusterServiceVersion, error) {
	raw, err := testData.ReadFile(filepath.Join("testdata", "fail-forward", version, "clusterserviceversion.yaml"))
	if err != nil {
		return nil, err
	}

	var clusterServiceVersion operatorsv1alpha1.ClusterServiceVersion
	gvk := operatorsv1alpha1.SchemeGroupVersion.WithKind("ClusterServiceVersion")
	obj, gotGvk, err := operatorsscheme.Codecs.UniversalDeserializer().Decode(raw, &gvk, &clusterServiceVersion)
	if err != nil {
		return nil, err
	}
	if gotGvk.String() != gvk.String() {
		return nil, fmt.Errorf("expcted to unmarshal to %v, got %v", gvk.String(), gotGvk.String())
	}

	return obj.(*operatorsv1alpha1.ClusterServiceVersion), nil
}

func deployCatalogSource(namespace, name string, packages ...string) (func(), error) {
	pms, csvs, err := loadData(packages...)
	if err != nil {
		return nil, fmt.Errorf("failed to load data: %w", err)
	}
	_, cleanup := createInternalCatalogSource(
		ctx.Ctx().KubeClient(), ctx.Ctx().OperatorClient(),
		name, namespace,
		pms, []apiextensionsv1.CustomResourceDefinition{}, csvs,
	)

	_, err = fetchCatalogSourceOnStatus(ctx.Ctx().OperatorClient(), name, namespace, catalogSourceRegistryPodSynced())
	if err != nil {
		err = fmt.Errorf("failed to ensure registry pod synced: %w", err)
	}
	return cleanup, err
}

func updateCatalogSource(namespace, name string, packages ...string) (func(), error) {
	pms, csvs, err := loadData(packages...)
	if err != nil {
		return nil, fmt.Errorf("failed to load data: %w", err)
	}

	By("updating the catalog content")
	if _, err := updateFBCCatalog(ctx.Ctx().OperatorClient(), name, namespace, pms, []apiextensionsv1.CustomResourceDefinition{}, csvs); err != nil {
		return nil, err
	}
	return func() {
		cleanupMagicCatalog(namespace, name)
	}, nil
}

// observedCatalog adds a package deprecation marker to this test's update.
// The subscription condition for that marker can only be produced after the
// catalog operator has read the updated source into its resolver cache.
func observedCatalog(manifests []registry.PackageManifest, csvs []operatorsv1alpha1.ClusterServiceVersion, marker string) ([]byte, error) {
	deprecation, err := json.Marshal(declcfg.Deprecation{
		Schema:  declcfg.SchemaDeprecation,
		Package: "test-package",
		Entries: []declcfg.DeprecationEntry{{
			Reference: declcfg.PackageScopedReference{Schema: declcfg.SchemaPackage},
			Message:   marker,
		}},
	})
	if err != nil {
		return nil, err
	}
	content := append(composeFBC(manifests, nil, csvs), append(deprecation, '\n')...)
	if len(content)+len(indexIgnoreValue) > fbcContentLimit {
		return nil, fmt.Errorf("catalog with observation marker exceeds ConfigMap limit")
	}
	return content, nil
}

var _ = Describe("Fail Forward Upgrades", Label("FailForward"), func() {

	var (
		generatedNamespace corev1.Namespace
		crclient           versioned.Interface
		c                  client.Client
	)

	BeforeEach(func() {
		crclient = newCRClient()
		c = ctx.Ctx().Client()

		By("creating the testing namespace with an OG that enabled fail forward behavior")
		namespaceName := genName("fail-forward-e2e-")
		og := operatorsv1.OperatorGroup{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("%s-operatorgroup", namespaceName),
				Namespace: namespaceName,
			},
			Spec: operatorsv1.OperatorGroupSpec{
				UpgradeStrategy: operatorsv1.UpgradeStrategyUnsafeFailForward,
			},
		}
		generatedNamespace = SetupGeneratedTestNamespaceWithOperatorGroup(namespaceName, og)
	})

	AfterEach(func() {
		By("deleting the testing namespace")
		TeardownNamespace(generatedNamespace.GetName())
	})

	When("an InstallPlan is reporting a failed state", func() {

		var (
			catalogSourceName      string
			subscription           *operatorsv1alpha1.Subscription
			originalInstallPlanRef *corev1.ObjectReference
			failedInstallPlanRef   *corev1.ObjectReference
			cleanups               []func()
		)

		BeforeEach(func() {
			By("deploying the testing catalog")
			catalogSourceName = genName("mc-ip-failed-")
			cleanup, deployError := deployCatalogSource(generatedNamespace.GetName(), catalogSourceName, "v0.1.0")
			Expect(deployError).To(BeNil())
			if cleanup != nil {
				cleanups = append(cleanups, cleanup)
			}

			By("creating the testing subscription")
			subscription = &operatorsv1alpha1.Subscription{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("%s-sub", catalogSourceName),
					Namespace: generatedNamespace.GetName(),
				},
				Spec: &operatorsv1alpha1.SubscriptionSpec{
					CatalogSource:          catalogSourceName,
					CatalogSourceNamespace: generatedNamespace.GetName(),
					Channel:                "stable",
					Package:                "test-package",
				},
			}
			Expect(c.Create(context.Background(), subscription)).To(BeNil())

			By("waiting until the subscription has an IP reference")
			subscription, err := fetchSubscription(crclient, subscription.GetNamespace(), subscription.GetName(), subscriptionHasInstallPlanChecker())
			Expect(err).Should(BeNil())

			originalInstallPlanRef = subscription.Status.InstallPlanRef

			By("waiting for the v0.1.0 CSV to report a succeeded phase")
			_, err = fetchCSV(crclient, generatedNamespace.GetName(), subscription.Status.CurrentCSV, buildCSVConditionChecker(operatorsv1alpha1.CSVPhaseSucceeded))
			Expect(err).ShouldNot(HaveOccurred())

			By("updating the catalog with a v0.2.0 bundle that has an invalid CSV")
			cleanup, deployError = updateCatalogSource(generatedNamespace.GetName(), catalogSourceName, "v0.1.0", "v0.2.0-invalid-csv")
			Expect(deployError).To(BeNil())
			if cleanup != nil {
				cleanups = append(cleanups, cleanup)
			}

			By("verifying the subscription is referencing a new installplan")
			subscription, err = fetchSubscription(crclient, subscription.GetNamespace(), subscription.GetName(), subscriptionHasInstallPlanDifferentChecker(originalInstallPlanRef.Name))
			Expect(err).Should(BeNil())

			By("waiting for the bad InstallPlan to report a failed installation state")
			failedInstallPlanRef = subscription.Status.InstallPlanRef
			_, err = fetchInstallPlan(GinkgoT(), crclient, failedInstallPlanRef.Name, failedInstallPlanRef.Namespace, buildInstallPlanPhaseCheckFunc(operatorsv1alpha1.InstallPlanPhaseFailed))
			Expect(err).To(BeNil())
		})
		AfterEach(func() {
			By("removing the testing catalog resources")
			for _, cleanup := range cleanups {
				cleanup()
			}
		})
		It("eventually reports a successful state when multiple bad versions are rolled forward", func() {
			By("updating the catalog with a v0.2.1 bundle that has an invalid CSV")
			cleanup, deployError := updateCatalogSource(generatedNamespace.GetName(), catalogSourceName, "v0.1.0", "v0.2.0-invalid-csv", "v0.2.1-invalid-csv")
			Expect(deployError).To(BeNil())
			if cleanup != nil {
				cleanups = append(cleanups, cleanup)
			}

			By("waiting for the subscription to have the example-operator.v0.2.1&invalid status.currentCSV")
			_, err := fetchSubscription(crclient, subscription.GetNamespace(), subscription.GetName(), subscriptionHasCurrentCSV("example-operator.v0.2.1&invalid"))
			Expect(err).Should(BeNil())

			By("verifying the subscription is referencing a new InstallPlan")
			subscription, err = fetchSubscription(crclient, subscription.GetNamespace(), subscription.GetName(), subscriptionHasInstallPlanDifferentChecker(originalInstallPlanRef.Name))
			Expect(err).Should(BeNil())

			By("waiting for the v0.2.1 InstallPlan to report a failed state")
			ref := subscription.Status.InstallPlanRef
			_, err = fetchInstallPlan(GinkgoT(), crclient, ref.Name, ref.Namespace, buildInstallPlanPhaseCheckFunc(operatorsv1alpha1.InstallPlanPhaseFailed))
			Expect(err).To(BeNil())

			By("updating the catalog with a fixed v0.3.0 bundle")
			cleanup, deployError = updateCatalogSource(generatedNamespace.GetName(), catalogSourceName, "v0.1.0", "v0.2.0-invalid-csv", "v0.2.1-invalid-csv", "v0.3.0-skips")
			Expect(deployError).To(BeNil())
			if cleanup != nil {
				cleanups = append(cleanups, cleanup)
			}

			By("waiting for the subscription to have the example-operator.v0.3.0 status.currentCSV")
			_, err = fetchSubscription(crclient, subscription.GetNamespace(), subscription.GetName(), subscriptionHasCurrentCSV("example-operator.v0.3.0"))
			Expect(err).Should(BeNil())

			By("verifying the subscription is referencing a new InstallPlan")
			subscription, err = fetchSubscription(crclient, subscription.GetNamespace(), subscription.GetName(), subscriptionHasInstallPlanDifferentChecker(originalInstallPlanRef.Name))
			Expect(err).Should(BeNil())

			By("waiting for the fixed v0.3.0 InstallPlan to report a successful state")
			ref = subscription.Status.InstallPlanRef
			_, err = fetchInstallPlan(GinkgoT(), crclient, ref.Name, ref.Namespace, buildInstallPlanPhaseCheckFunc(operatorsv1alpha1.InstallPlanPhaseComplete))
			Expect(err).To(BeNil())
		})

		It("[FLAKE] eventually reports a successful state when using skip ranges", func() {
			By("updating the catalog with a fixed v0.3.0 bundle")
			cleanup, deployError := updateCatalogSource(generatedNamespace.GetName(), catalogSourceName, "v0.3.0-skip-range")
			Expect(deployError).To(BeNil())
			if cleanup != nil {
				cleanups = append(cleanups, cleanup)
			}

			By("waiting for the subscription to have the example-operator.v0.3.0 status.currentCSV")
			_, err := fetchSubscription(crclient, subscription.GetNamespace(), subscription.GetName(), subscriptionHasCurrentCSV("example-operator.v0.3.0"))
			Expect(err).Should(BeNil())

			By("verifying the subscription is referencing a new InstallPlan")
			subscription, err = fetchSubscription(crclient, subscription.GetNamespace(), subscription.GetName(), subscriptionHasInstallPlanDifferentChecker(originalInstallPlanRef.Name))
			Expect(err).Should(BeNil())

			By("waiting for the fixed v0.3.0 InstallPlan to report a successful state")
			ref := subscription.Status.InstallPlanRef
			_, err = fetchInstallPlan(GinkgoT(), crclient, ref.Name, ref.Namespace, buildInstallPlanPhaseCheckFunc(operatorsv1alpha1.InstallPlanPhaseComplete))
			Expect(err).To(BeNil())
		})
		It("eventually reports a successful state when using skips", func() {
			By("updating the catalog with a fixed v0.3.0 bundle")
			cleanup, deployError := updateCatalogSource(generatedNamespace.GetName(), catalogSourceName, "v0.1.0", "v0.2.0-invalid-csv", "v0.3.0-skips")
			Expect(deployError).To(BeNil())
			if cleanup != nil {
				cleanups = append(cleanups, cleanup)
			}

			By("waiting for the subscription to have the example-operator.v0.3.0 status.currentCSV")
			_, err := fetchSubscription(crclient, subscription.GetNamespace(), subscription.GetName(), subscriptionHasCurrentCSV("example-operator.v0.3.0"))
			Expect(err).Should(BeNil())

			By("verifying the subscription is referencing a new InstallPlan")
			subscription, err = fetchSubscription(crclient, subscription.GetNamespace(), subscription.GetName(), subscriptionHasInstallPlanDifferentChecker(originalInstallPlanRef.Name))
			Expect(err).Should(BeNil())

			By("waiting for the fixed v0.3.0 InstallPlan to report a successful state")
			ref := subscription.Status.InstallPlanRef
			_, err = fetchInstallPlan(GinkgoT(), crclient, ref.Name, ref.Namespace, buildInstallPlanPhaseCheckFunc(operatorsv1alpha1.InstallPlanPhaseComplete))
			Expect(err).To(BeNil())
		})
		It("eventually reports a failed state when using replaces", func() {
			By("updating the catalog with a source-specific observation marker")
			manifests, csvs, err := loadData("v0.1.0", "v0.2.0-invalid-csv", "v0.3.0-replaces-invalid-csv")
			Expect(err).NotTo(HaveOccurred())
			marker := "updated catalog observed for " + catalogSourceName
			content, err := observedCatalog(manifests, csvs, marker)
			Expect(err).NotTo(HaveOccurred())
			provider, err := NewRawFileBasedCatalogProvider(string(content))
			Expect(err).NotTo(HaveOccurred())
			catalog := NewMagicCatalog(c, generatedNamespace.GetName(), catalogSourceName, provider)
			Expect(catalog.UpdateCatalog(context.Background(), provider)).To(Succeed())

			// The deprecation is present only in the updated catalog. Its
			// subscription condition comes from the catalog operator's
			// resolver cache, not merely the replacement pod's readiness.
			By("waiting for the resolver to observe the updated catalog")
			Eventually(func(g Gomega) {
				current := &operatorsv1alpha1.Subscription{}
				g.Expect(c.Get(context.Background(), client.ObjectKeyFromObject(subscription), current)).To(Succeed())
				condition := current.Status.GetCondition(operatorsv1alpha1.SubscriptionPackageDeprecated)
				g.Expect(condition.Status).To(Equal(corev1.ConditionTrue))
				g.Expect(condition.Message).To(Equal("olm.package/test-package: " + marker))
			}).Should(Succeed())

			By("waiting for the subscription to maintain the example-operator.v0.2.0&invalid status.currentCSV")
			Consistently(subscriptionCurrentCSVGetter(crclient, subscription.GetNamespace(), subscription.GetName())).Should(Equal("example-operator.v0.2.0&invalid"))

			By("verifying the subscription is referencing the same InstallPlan")
			subscription, err := fetchSubscription(crclient, subscription.GetNamespace(), subscription.GetName(), subscriptionHasInstallPlanChecker())
			Expect(err).Should(BeNil())
			Expect(subscription.Status.InstallPlanRef.Name).To(Equal(failedInstallPlanRef.Name))
		})
	})
	XWhen("a CSV resource is in a failed state (https://github.com/operator-framework/operator-lifecycle-manager/issues/3573)", func() {

		var (
			catalogSourceName string
			subscription      *operatorsv1alpha1.Subscription
			cleanups          []func()
		)

		BeforeEach(func() {
			By("deploying the testing catalog")
			catalogSourceName = genName("mc-csv-failed-")
			cleanup, deployError := deployCatalogSource(generatedNamespace.GetName(), catalogSourceName, "v0.1.0")
			Expect(deployError).To(BeNil())
			if cleanup != nil {
				cleanups = append(cleanups, cleanup)
			}

			By("creating the testing subscription")
			subscription = &operatorsv1alpha1.Subscription{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("%s-sub", catalogSourceName),
					Namespace: generatedNamespace.GetName(),
				},
				Spec: &operatorsv1alpha1.SubscriptionSpec{
					CatalogSource:          catalogSourceName,
					CatalogSourceNamespace: generatedNamespace.GetName(),
					Channel:                "stable",
					Package:                "test-package",
				},
			}
			Expect(c.Create(context.Background(), subscription)).To(BeNil())

			By("waiting until the subscription has an IP reference")
			subscription, err := fetchSubscription(crclient, subscription.GetNamespace(), subscription.GetName(), subscriptionHasInstallPlanChecker())
			Expect(err).Should(BeNil())

			By("waiting for the v0.1.0 CSV to report a succeeded phase")
			_, err = fetchCSV(crclient, generatedNamespace.GetName(), subscription.Status.CurrentCSV, buildCSVConditionChecker(operatorsv1alpha1.CSVPhaseSucceeded))
			Expect(err).ShouldNot(HaveOccurred())

			By("updating the catalog with a broken v0.2.0 csv")
			cleanup, deployError = updateCatalogSource(generatedNamespace.GetName(), catalogSourceName, "v0.1.0", "v0.2.0-invalid-deployment")
			Expect(deployError).To(BeNil())
			if cleanup != nil {
				cleanups = append(cleanups, cleanup)
			}

			badCSV := "example-operator.v0.2.0"
			By("verifying the subscription has installed the current csv")
			subscription, err = fetchSubscription(crclient, subscription.GetNamespace(), subscription.GetName(), subscriptionHasCurrentCSV(badCSV))
			Expect(err).Should(BeNil())

			By("waiting for the bad CSV to report a failed state")
			_, err = fetchCSV(crclient, generatedNamespace.GetName(), subscription.Status.CurrentCSV, csvFailedChecker)
			Expect(err).To(BeNil())

		})

		AfterEach(func() {
			By("removing the testing catalog resources")
			for _, cleanup := range cleanups {
				cleanup()
			}
		})

		It("eventually reports a successful state when using skip ranges", func() {
			By("patching the catalog with a fixed version")
			cleanup, deployError := updateCatalogSource(generatedNamespace.GetName(), catalogSourceName, "v0.1.0", "v0.2.0-invalid-deployment", "v0.3.0-skip-range")
			Expect(deployError).To(BeNil())
			if cleanup != nil {
				cleanups = append(cleanups, cleanup)
			}

			By("waiting for the subscription to have the example-operator.v0.3.0 status.currentCSV")
			_, err := fetchSubscription(crclient, subscription.GetNamespace(), subscription.GetName(), subscriptionHasCurrentCSV("example-operator.v0.3.0"))
			Expect(err).Should(BeNil())
		})

		It("eventually reports a successful state when using skips", func() {
			By("patching the catalog with a fixed version")
			cleanup, deployError := updateCatalogSource(generatedNamespace.GetName(), catalogSourceName, "v0.1.0", "v0.2.0-invalid-deployment", "v0.3.0-skips")
			Expect(deployError).To(BeNil())
			if cleanup != nil {
				cleanups = append(cleanups, cleanup)
			}

			By("waiting for the subscription to have the example-operator.v0.3.0 status.currentCSV")
			_, err := fetchSubscription(crclient, subscription.GetNamespace(), subscription.GetName(), subscriptionHasCurrentCSV("example-operator.v0.3.0"))
			Expect(err).Should(BeNil())
		})

		It("[FLAKE] eventually reports a successful state when using replaces", func() {
			By("patching the catalog with a fixed version")
			cleanup, deployError := updateCatalogSource(generatedNamespace.GetName(), catalogSourceName, "v0.1.0", "v0.2.0-invalid-deployment", "v0.3.0-replaces-invalid-deployment")
			Expect(deployError).To(BeNil())
			if cleanup != nil {
				cleanups = append(cleanups, cleanup)
			}

			By("waiting for the subscription to have the example-operator.v0.3.0 status.currentCSV")
			_, err := fetchSubscription(crclient, subscription.GetNamespace(), subscription.GetName(), subscriptionHasCurrentCSV("example-operator.v0.3.0"))
			Expect(err).Should(BeNil())
		})
	})
})
