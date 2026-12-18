package olm

import (
	"context"
	"crypto/elliptic"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/operator-framework/api/pkg/operators/v1alpha1"

	"github.com/operator-framework/operator-lifecycle-manager/pkg/controller/certs"
	"github.com/operator-framework/operator-lifecycle-manager/pkg/controller/install"
)

// TestCollapseCABundleGates covers the gates that defer the collapse of a
// multi-CA CABundle back to the current CA. The collapse must keep the
// previously trusted CAs while the deployment may still serve certificates
// signed by them: when the cached deployment revision predates the rotation
// that appended the current CA, and while the rollout that serves the current
// CA has not completed. Only a completed rollout collapses the bundle.
//
// TestCAP384Rotation marks the deployment rolled out before every sync, so it
// only observes the collapse with both gates open.
func TestCollapseCABundleGates(t *testing.T) {
	logrus.SetLevel(logrus.DebugLevel)
	namespace := "ns"

	// The interim bundle of an in-flight rotation: the rotated CA is
	// appended as the current (last) CA and the previously trusted CA
	// remains trusted until the rollout completes.
	expiration := install.CalculateCertExpiration(time.Now())
	previousCA, err := generateCAWithCurve(elliptic.P256(), expiration, install.Organization)
	require.NoError(t, err)
	previousCAPEM, _, err := previousCA.ToPEM()
	require.NoError(t, err)
	currentCA, err := generateCAWithCurve(elliptic.P384(), expiration, install.Organization)
	require.NoError(t, err)
	currentCAPEM, _, err := currentCA.ToPEM()
	require.NoError(t, err)
	bundle := append(append([]byte{}, previousCAPEM...), currentCAPEM...)

	previousCAHash := certs.PEMSHA256(previousCAPEM)
	currentCAHash := certs.PEMSHA256(currentCAPEM)

	// deploymentFor returns a deployment whose rollout has completed
	// (generation observed, all replicas updated and available) and whose
	// pod template carries the given CA hash.
	deploymentFor := func(caHash string, mutate func(dep *appsv1.Deployment)) *appsv1.Deployment {
		dep := deployment("a1", namespace, "sa", map[string]string{install.OLMCAHashAnnotationKey: caHash})
		dep.Generation = 1
		dep.Status.ObservedGeneration = 1
		if mutate != nil {
			mutate(dep)
		}
		return dep
	}

	tests := []struct {
		name            string
		deployment      *appsv1.Deployment
		expectCollapsed bool
	}{
		{
			// The informer cache may still show the revision from before
			// the rotation that appended the current CA, with the steady
			// status of a previously completed rollout.
			name:       "bundle kept while cached deployment carries the previous CA hash",
			deployment: deploymentFor(previousCAHash, nil),
		},
		{
			name: "bundle kept while the rollout serving the current CA is not observed",
			deployment: deploymentFor(currentCAHash, func(dep *appsv1.Deployment) {
				dep.Generation = 2
				dep.Status.ObservedGeneration = 1
			}),
		},
		{
			name: "bundle kept while the rollout serving the current CA is not available",
			deployment: deploymentFor(currentCAHash, func(dep *appsv1.Deployment) {
				dep.Status.AvailableReplicas = 0
				dep.Status.Conditions = []appsv1.DeploymentCondition{{
					Type:   appsv1.DeploymentAvailable,
					Status: corev1.ConditionFalse,
				}}
			}),
		},
		{
			name: "bundle kept while the rollout serving the current CA terminates outdated replicas",
			deployment: deploymentFor(currentCAHash, func(dep *appsv1.Deployment) {
				dep.Status.Replicas = 2
				dep.Status.UpdatedReplicas = 1
			}),
		},
		{
			name:            "bundle collapsed once the rollout serving the current CA completes",
			deployment:      deploymentFor(currentCAHash, nil),
			expectCollapsed: true,
		},
		{
			// A missing deployment cannot confirm a completed rollout; the
			// collapse is retried on a later sync.
			name:       "bundle kept while the deployment is missing",
			deployment: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.TODO())
			defer cancel()

			k8sObjs := []runtime.Object{}
			if tt.deployment != nil {
				k8sObjs = append(k8sObjs, tt.deployment)
			}
			op, err := NewFakeOperator(
				ctx,
				withNamespaces(namespace, "kube-system"),
				withK8sObjs(k8sObjs...),
				withOperatorNamespace(namespace),
			)
			require.NoError(t, err)

			csv := &v1alpha1.ClusterServiceVersion{
				ObjectMeta: metav1.ObjectMeta{Name: "csv1", Namespace: namespace},
			}

			var collapsed []byte
			require.NoError(t, op.collapseCABundle(csv, "a1", bundle, func(current []byte) error {
				collapsed = current
				return nil
			}))

			if tt.expectCollapsed {
				require.Equal(t, currentCAPEM, collapsed)
			} else {
				require.Nil(t, collapsed)
			}
		})
	}
}
