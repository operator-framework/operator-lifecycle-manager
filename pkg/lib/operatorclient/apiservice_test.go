package operatorclient

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiregistrationv1 "k8s.io/kube-aggregator/pkg/apis/apiregistration/v1"
	apiregistrationclient "k8s.io/kube-aggregator/pkg/client/clientset_generated/clientset"
	"k8s.io/utils/ptr"
)

// testAPIService returns an APIService fixture for the given name, which must follow the
// <version>.<group> naming convention, carrying the given resourceVersion and CABundle.
func testAPIService(name, resourceVersion string, caBundle []byte) *apiregistrationv1.APIService {
	version, group, _ := strings.Cut(name, ".")
	return &apiregistrationv1.APIService{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			ResourceVersion: resourceVersion,
		},
		Spec: apiregistrationv1.APIServiceSpec{
			Group:                group,
			Version:              version,
			GroupPriorityMinimum: 2000,
			VersionPriority:      15,
			// A service reference makes this a service-backed APIService,
			// which is the only kind that may carry a CABundle. The Service
			// itself does not need to exist.
			Service: &apiregistrationv1.ServiceReference{
				Namespace: "default",
				Name:      strings.ReplaceAll(name, ".", "-"),
				Port:      ptr.To[int32](443),
			},
			CABundle: caBundle,
		},
	}
}

// newTestClient returns an operator client backed by the envtest apiserver, alongside the
// underlying APIService clientset for arranging cluster state.
func newTestClient(t *testing.T) (ClientInterface, *apiregistrationclient.Clientset) {
	t.Helper()
	regClient, err := apiregistrationclient.NewForConfig(envtestConfig)
	require.NoError(t, err)
	return NewClient(nil, nil, regClient), regClient
}

// createAPIService creates the given APIService against the envtest apiserver and returns the
// stored object, including the resourceVersion the apiserver assigned. The kube-aggregator's
// availability controller writes a status condition onto a service-backed APIService shortly
// after creation, bumping its resourceVersion; creation is not treated as complete until that
// write has landed, so the tests begin from a quiesced object.
func createAPIService(t *testing.T, regClient *apiregistrationclient.Clientset, name string, caBundle []byte) *apiregistrationv1.APIService {
	t.Helper()
	_, err := regClient.ApiregistrationV1().APIServices().Create(context.TODO(), testAPIService(name, "", caBundle), metav1.CreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = regClient.ApiregistrationV1().APIServices().Delete(context.TODO(), name, metav1.DeleteOptions{})
	})
	require.Eventually(t, func() bool {
		current, err := regClient.ApiregistrationV1().APIServices().Get(context.TODO(), name, metav1.GetOptions{})
		if err != nil {
			return false
		}
		return len(current.Status.Conditions) > 0
	}, 10*time.Second, 10*time.Millisecond)
	return getAPIService(t, regClient, name)
}

func getAPIService(t *testing.T, regClient *apiregistrationclient.Clientset, name string) *apiregistrationv1.APIService {
	t.Helper()
	stored, err := regClient.ApiregistrationV1().APIServices().Get(context.TODO(), name, metav1.GetOptions{})
	require.NoError(t, err)
	return stored
}

func TestUpdateAPIService(t *testing.T) {
	t.Run("applies the update when the caller's read is current", func(t *testing.T) {
		require := require.New(t)

		opClient, regClient := newTestClient(t)
		existing := createAPIService(t, regClient, "v1.fresh.example.com", []byte("ca-a"))

		modified := existing.DeepCopy()
		modified.Spec.CABundle = []byte("ca-b")

		updated, err := opClient.UpdateAPIService(modified)

		require.NoError(err)
		require.Equal([]byte("ca-b"), updated.Spec.CABundle)
		require.NotEqual(existing.ResourceVersion, updated.ResourceVersion)
		require.Equal([]byte("ca-b"), getAPIService(t, regClient, "v1.fresh.example.com").Spec.CABundle)
	})

	t.Run("conflicts when the APIService changed since the caller's read", func(t *testing.T) {
		require := require.New(t)

		opClient, regClient := newTestClient(t)
		existing := createAPIService(t, regClient, "v1.stale.example.com", []byte("ca-a"))

		// The caller reads the APIService (e.g. from an informer cache) and
		// decides to write based on it.
		caller := existing.DeepCopy()
		caller.Spec.CABundle = []byte("ca-b")

		// A concurrent write (e.g. a replacing CSV's install appending a CA)
		// lands between the caller's read and its update.
		concurrent := existing.DeepCopy()
		concurrent.Spec.CABundle = []byte("ca-a-ca-c")
		_, err := regClient.ApiregistrationV1().APIServices().Update(context.TODO(), concurrent, metav1.UpdateOptions{})
		require.NoError(err)

		_, err = opClient.UpdateAPIService(caller)

		require.Error(err)
		require.True(apierrors.IsConflict(err))
		// The concurrent write is not clobbered.
		require.Equal([]byte("ca-a-ca-c"), getAPIService(t, regClient, "v1.stale.example.com").Spec.CABundle)
	})

	t.Run("does not precondition when the caller's object has no resourceVersion", func(t *testing.T) {
		require := require.New(t)

		opClient, regClient := newTestClient(t)
		existing := createAPIService(t, regClient, "v1.unversioned.example.com", []byte("ca-a"))

		// A caller whose object carries no resourceVersion (e.g. the
		// AlreadyExists fallback of CreateAPIService) sends no precondition.
		modified := existing.DeepCopy()
		modified.ResourceVersion = ""

		// A concurrent write lands before the caller's update, so a
		// preconditioned patch would be rejected.
		concurrent := existing.DeepCopy()
		concurrent.Spec.CABundle = []byte("ca-a-ca-c")
		_, err := regClient.ApiregistrationV1().APIServices().Update(context.TODO(), concurrent, metav1.UpdateOptions{})
		require.NoError(err)

		modified.Spec.CABundle = []byte("ca-b")
		_, err = opClient.UpdateAPIService(modified)

		require.NoError(err)
		require.Equal([]byte("ca-b"), getAPIService(t, regClient, "v1.unversioned.example.com").Spec.CABundle)
	})

	t.Run("apiservice not found", func(t *testing.T) {
		require := require.New(t)

		opClient, _ := newTestClient(t)

		_, err := opClient.UpdateAPIService(testAPIService("v1.nonexistent.example.com", "1", []byte("ca-a")))

		require.Error(err)
		require.True(apierrors.IsNotFound(err))
	})
}
