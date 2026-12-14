package e2e

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	operatorsv1 "github.com/operator-framework/api/pkg/operators/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/operator-framework/operator-lifecycle-manager/test/e2e/ctx"
)

// Serial: the specs toggle the cluster-wide OLMConfig, so they must not run
// concurrently with each other or with other specs on parallel nodes.
var _ = Describe("Disabling role aggregation", Serial, Label("DisablingRoleAggregation"), func() {
	// expectRoleAggregationCondition waits for the OLMConfig to report the
	// expected role aggregation condition. Converging can require OLM to
	// relabel existing provided-API roles first, so allow for CSV resyncs.
	expectRoleAggregationCondition := func(expected metav1.Condition) {
		Eventually(func() error {
			olmConfig, err := ctx.Ctx().OperatorClient().OperatorsV1().OLMConfigs().Get(context.TODO(), "cluster", metav1.GetOptions{})
			if err != nil {
				return err
			}

			found := meta.FindStatusCondition(olmConfig.Status.Conditions, operatorsv1.DisabledRoleAggregationConditionType)
			if found == nil {
				return fmt.Errorf("%s condition not found", operatorsv1.DisabledRoleAggregationConditionType)
			}

			if found.Reason != expected.Reason || found.Message != expected.Message || found.Status != expected.Status {
				return fmt.Errorf("condition does not have expected reason, message, and status. Expected %v, got %v", expected, found)
			}

			// The copied CSVs condition must still be reported alongside.
			if meta.FindStatusCondition(olmConfig.Status.Conditions, operatorsv1.DisabledCopiedCSVsConditionType) == nil {
				return fmt.Errorf("%s condition not found", operatorsv1.DisabledCopiedCSVsConditionType)
			}
			return nil
		}).WithTimeout(5 * time.Minute).WithPolling(time.Second).Should(Succeed())
	}

	When("role aggregation is disabled", func() {
		BeforeEach(func() {
			Expect(patchOlmConfigRoleAggregation(ctx.Ctx().OperatorClient(), true, nil)).To(Succeed())
		})

		AfterEach(func() {
			By(`Restore the suite-wide default of role aggregation enabled`)
			Expect(patchOlmConfigRoleAggregation(ctx.Ctx().OperatorClient(), false, nil)).To(Succeed())
		})

		It("should be reflected in the olmConfig.Status.Condition array that all provided API roles match the policy", func() {
			expectRoleAggregationCondition(metav1.Condition{
				Reason:  "RoleAggregationDisabled",
				Message: "Role aggregation is disabled and all provided API roles match the policy",
				Status:  metav1.ConditionTrue,
			})
		})
	})

	When("role aggregation is toggled back on", func() {
		BeforeEach(func() {
			Expect(patchOlmConfigRoleAggregation(ctx.Ctx().OperatorClient(), true, nil)).To(Succeed())
			expectRoleAggregationCondition(metav1.Condition{
				Reason:  "RoleAggregationDisabled",
				Message: "Role aggregation is disabled and all provided API roles match the policy",
				Status:  metav1.ConditionTrue,
			})
			Expect(patchOlmConfigRoleAggregation(ctx.Ctx().OperatorClient(), false, nil)).To(Succeed())
		})

		It("should be reflected in the olmConfig.Status.Condition array that all provided API roles match the policy", func() {
			expectRoleAggregationCondition(metav1.Condition{
				Reason:  "RoleAggregationEnabled",
				Message: "Role aggregation is enabled and all provided API roles match the policy",
				Status:  metav1.ConditionFalse,
			})
		})
	})
})
