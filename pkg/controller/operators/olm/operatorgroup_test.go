package olm

import (
	stderrors "errors"
	"fmt"
	"testing"

	"github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	ktesting "k8s.io/client-go/testing"

	operatorsv1 "github.com/operator-framework/api/pkg/operators/v1"
	"github.com/operator-framework/api/pkg/operators/v1alpha1"
	"github.com/operator-framework/operator-lifecycle-manager/pkg/api/client/clientset/versioned/fake"
	listersv1alpha1 "github.com/operator-framework/operator-lifecycle-manager/pkg/api/client/listers/operators/v1alpha1"
	"github.com/operator-framework/operator-lifecycle-manager/pkg/controller/install"
	"github.com/operator-framework/operator-lifecycle-manager/pkg/controller/registry/resolver/cache"
	"github.com/operator-framework/operator-lifecycle-manager/pkg/lib/operatorlister/operatorlisterfakes"
	"github.com/operator-framework/operator-registry/v2/pkg/registry"
)

func TestCopyToNamespace(t *testing.T) {
	gvr := v1alpha1.SchemeGroupVersion.WithResource("clusterserviceversions")

	for _, tc := range []struct {
		Name                    string
		FromNamespace           string
		ToNamespace             string
		Prototype               v1alpha1.ClusterServiceVersion
		ExistingCopy            *v1alpha1.ClusterServiceVersion
		CachedSpecHashMatches   bool
		CachedStatusHashMatches bool
		ExpectedResult          *v1alpha1.ClusterServiceVersion
		ExpectedError           error
		ExpectedActions         []ktesting.Action
	}{
		{
			Name:          "copy to original namespace returns error",
			FromNamespace: "samesies",
			ToNamespace:   "samesies",
			ExpectedError: fmt.Errorf("bug: can not copy to active namespace samesies"),
		},
		{
			Name:          "copy created if does not exist",
			FromNamespace: "from",
			ToNamespace:   "to",
			Prototype: v1alpha1.ClusterServiceVersion{
				ObjectMeta: copiedCSVTestMetadata("name", "", "", ""),
				Spec: v1alpha1.ClusterServiceVersionSpec{
					Replaces: "replacee",
				},
				Status: v1alpha1.ClusterServiceVersionStatus{
					Phase: "waxing gibbous",
				},
			},
			ExpectedActions: []ktesting.Action{
				ktesting.NewCreateAction(gvr, "to", &v1alpha1.ClusterServiceVersion{
					ObjectMeta: copiedCSVTestMetadata("name", "to", "", ""),
					Spec: v1alpha1.ClusterServiceVersionSpec{
						Replaces: "replacee",
					},
					Status: v1alpha1.ClusterServiceVersionStatus{
						Phase: "waxing gibbous",
					},
				}),
				ktesting.NewUpdateSubresourceAction(gvr, "status", "to", &v1alpha1.ClusterServiceVersion{
					ObjectMeta: copiedCSVTestMetadata("name", "to", "", ""),
					Spec: v1alpha1.ClusterServiceVersionSpec{
						Replaces: "replacee",
					},
					Status: v1alpha1.ClusterServiceVersionStatus{
						Phase: "waxing gibbous",
					},
				}),
			},
			ExpectedResult: &v1alpha1.ClusterServiceVersion{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "name",
					Namespace: "to",
				},
			},
		},
		{
			Name:          "copy updated if hash differs",
			FromNamespace: "from",
			ToNamespace:   "to",
			Prototype: v1alpha1.ClusterServiceVersion{
				ObjectMeta: copiedCSVTestMetadata("name", "", "", ""),
				Spec: v1alpha1.ClusterServiceVersionSpec{
					Replaces: "replacee",
				},
				Status: v1alpha1.ClusterServiceVersionStatus{
					Phase: "waxing gibbous",
				},
			},
			ExistingCopy: &v1alpha1.ClusterServiceVersion{
				ObjectMeta: copiedCSVTestMetadata("name", "to", "uid", "42"),
				Spec: v1alpha1.ClusterServiceVersionSpec{
					Replaces: "replacee-old",
				},
				Status: v1alpha1.ClusterServiceVersionStatus{
					Phase: "waxing gibbous",
				},
			},
			CachedStatusHashMatches: true,
			ExpectedResult: &v1alpha1.ClusterServiceVersion{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "name",
					Namespace: "to",
					UID:       "uid",
				},
			},
			ExpectedActions: []ktesting.Action{
				ktesting.NewGetAction(gvr, "to", "name"),
				ktesting.NewUpdateAction(gvr, "to", &v1alpha1.ClusterServiceVersion{
					ObjectMeta: copiedCSVTestMetadata("name", "to", "uid", "42"),
					Spec: v1alpha1.ClusterServiceVersionSpec{
						Replaces: "replacee",
					},
					Status: v1alpha1.ClusterServiceVersionStatus{
						Phase: "waxing gibbous",
					},
				}),
			},
		},
		{
			Name:          "copy status updated if status hash differs",
			FromNamespace: "from",
			ToNamespace:   "to",
			Prototype: v1alpha1.ClusterServiceVersion{
				ObjectMeta: copiedCSVTestMetadata("name", "", "", ""),
				Spec: v1alpha1.ClusterServiceVersionSpec{
					Replaces: "replacee",
				},
				Status: v1alpha1.ClusterServiceVersionStatus{
					Phase: "waxing gibbous",
				},
			},
			ExistingCopy: &v1alpha1.ClusterServiceVersion{
				ObjectMeta: copiedCSVTestMetadata("name", "to", "uid", "42"),
				Spec: v1alpha1.ClusterServiceVersionSpec{
					Replaces: "replacee",
				},
				Status: v1alpha1.ClusterServiceVersionStatus{
					Phase: "waning gibbous",
				},
			},
			CachedSpecHashMatches: true,
			ExpectedResult: &v1alpha1.ClusterServiceVersion{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "name",
					Namespace: "to",
					UID:       "uid",
				},
			},
			ExpectedActions: []ktesting.Action{
				ktesting.NewGetAction(gvr, "to", "name"),
				ktesting.NewUpdateSubresourceAction(gvr, "status", "to", &v1alpha1.ClusterServiceVersion{
					ObjectMeta: copiedCSVTestMetadata("name", "to", "uid", "42"),
					Spec: v1alpha1.ClusterServiceVersionSpec{
						Replaces: "replacee",
					},
					Status: v1alpha1.ClusterServiceVersionStatus{
						Phase: "waxing gibbous",
					},
				}),
			},
		},
		{
			Name:          "copy and copy status updated if both hashes differ",
			FromNamespace: "from",
			ToNamespace:   "to",
			Prototype: v1alpha1.ClusterServiceVersion{
				ObjectMeta: copiedCSVTestMetadata("name", "", "", ""),
				Spec: v1alpha1.ClusterServiceVersionSpec{
					Replaces: "replacee",
				},
				Status: v1alpha1.ClusterServiceVersionStatus{
					Phase: "waxing gibbous",
				},
			},
			ExistingCopy: &v1alpha1.ClusterServiceVersion{
				ObjectMeta: copiedCSVTestMetadata("name", "to", "uid", "42"),
				Spec: v1alpha1.ClusterServiceVersionSpec{
					Replaces: "replacee-old",
				},
				Status: v1alpha1.ClusterServiceVersionStatus{
					Phase: "waning gibbous",
				},
			},
			ExpectedResult: &v1alpha1.ClusterServiceVersion{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "name",
					Namespace: "to",
					UID:       "uid",
				},
			},
			ExpectedActions: []ktesting.Action{
				ktesting.NewGetAction(gvr, "to", "name"),
				ktesting.NewUpdateAction(gvr, "to", &v1alpha1.ClusterServiceVersion{
					ObjectMeta: copiedCSVTestMetadata("name", "to", "uid", "42"),
					Spec: v1alpha1.ClusterServiceVersionSpec{
						Replaces: "replacee",
					},
					Status: v1alpha1.ClusterServiceVersionStatus{
						Phase: "waxing gibbous",
					},
				}),
				ktesting.NewUpdateSubresourceAction(gvr, "status", "to", &v1alpha1.ClusterServiceVersion{
					ObjectMeta: copiedCSVTestMetadata("name", "to", "uid", "42"),
					Spec: v1alpha1.ClusterServiceVersionSpec{
						Replaces: "replacee",
					},
					Status: v1alpha1.ClusterServiceVersionStatus{
						Phase: "waxing gibbous",
					},
				}),
			},
		},
		{
			Name:          "no action taken if neither hash differs",
			FromNamespace: "from",
			ToNamespace:   "to",
			Prototype: v1alpha1.ClusterServiceVersion{
				ObjectMeta: metav1.ObjectMeta{
					Name: "name",
				},
				Spec: v1alpha1.ClusterServiceVersionSpec{
					Replaces: "replacee",
				},
				Status: v1alpha1.ClusterServiceVersionStatus{
					Phase: "waxing gibbous",
				},
			},
			ExistingCopy: &v1alpha1.ClusterServiceVersion{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "name",
					Namespace:       "to",
					UID:             "uid",
					ResourceVersion: "42",
				},
				Spec: v1alpha1.ClusterServiceVersionSpec{
					Replaces: "replacee",
				},
				Status: v1alpha1.ClusterServiceVersionStatus{
					Phase: "waxing gibbous",
				},
			},
			CachedSpecHashMatches:   true,
			CachedStatusHashMatches: true,
			ExpectedResult: &v1alpha1.ClusterServiceVersion{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "name",
					Namespace: "to",
					UID:       "uid",
				},
			},
		},
		{
			Name:          "no writes if cached hashes are stale but live object matches",
			FromNamespace: "from",
			ToNamespace:   "to",
			Prototype: v1alpha1.ClusterServiceVersion{
				ObjectMeta: copiedCSVTestMetadata("name", "", "", ""),
				Spec: v1alpha1.ClusterServiceVersionSpec{
					Replaces: "replacee",
				},
				Status: v1alpha1.ClusterServiceVersionStatus{
					Phase: "waxing gibbous",
				},
			},
			ExistingCopy: &v1alpha1.ClusterServiceVersion{
				ObjectMeta: copiedCSVTestMetadata("name", "to", "uid", "42"),
				Spec: v1alpha1.ClusterServiceVersionSpec{
					Replaces: "replacee",
				},
				Status: v1alpha1.ClusterServiceVersionStatus{
					Phase: "waxing gibbous",
				},
			},
			ExpectedActions: []ktesting.Action{
				ktesting.NewGetAction(gvr, "to", "name"),
			},
			ExpectedResult: &v1alpha1.ClusterServiceVersion{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "name",
					Namespace: "to",
					UID:       "uid",
				},
			},
		},
	} {
		t.Run(tc.Name, func(t *testing.T) {
			specHash, statusHash, err := copyableCSVHash(&tc.Prototype)
			require.NoError(t, err)

			lister := &operatorlisterfakes.FakeOperatorLister{}
			v1alpha1lister := &operatorlisterfakes.FakeOperatorsV1alpha1Lister{}
			lister.OperatorsV1alpha1Returns(v1alpha1lister)
			//nolint:staticcheck // SA1019: NewClientset not available until apply configurations are generated
			client := fake.NewSimpleClientset()

			if tc.ExistingCopy != nil {
				live := tc.ExistingCopy.DeepCopy()
				existing := live.DeepCopy()
				existing.Spec = v1alpha1.ClusterServiceVersionSpec{}
				existing.Status = v1alpha1.ClusterServiceVersionStatus{}
				existing.Annotations = map[string]string{
					copyCSVSpecHash:   changedHashIf(!tc.CachedSpecHashMatches, specHash),
					copyCSVStatusHash: changedHashIf(!tc.CachedStatusHashMatches, statusHash),
				}
				if value, ok := live.Annotations[operatorsv1.OperatorGroupAnnotationKey]; ok {
					existing.Annotations[operatorsv1.OperatorGroupAnnotationKey] = value
				}
				if value, ok := live.Annotations[operatorsv1.OperatorGroupNamespaceAnnotationKey]; ok {
					existing.Annotations[operatorsv1.OperatorGroupNamespaceAnnotationKey] = value
				}
				//nolint:staticcheck // SA1019: NewClientset not available until apply configurations are generated
				client = fake.NewSimpleClientset(live)
				v1alpha1lister.ClusterServiceVersionListerReturns(FakeClusterServiceVersionLister{existing})
			} else {
				v1alpha1lister.ClusterServiceVersionListerReturns(FakeClusterServiceVersionLister(nil))
			}

			logger, _ := test.NewNullLogger()
			o := &Operator{
				copiedCSVLister: v1alpha1lister.ClusterServiceVersionLister(),
				client:          client,
				logger:          logger,
			}

			result, err := o.copyToNamespace(tc.Prototype.DeepCopy(), tc.FromNamespace, tc.ToNamespace, specHash, statusHash)

			if tc.ExpectedError == nil {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.ExpectedError.Error())
			}
			assert.Equal(t, tc.ExpectedResult, result)

			actions := client.Actions()
			if len(actions) == 0 {
				actions = nil
			}
			assert.Equal(t, tc.ExpectedActions, actions)
		})
	}
}

func changedHashIf(changed bool, hash string) string {
	if changed {
		return hash + "-changed"
	}
	return hash
}

func copiedCSVTestMetadata(name, namespace, uid, resourceVersion string) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name:            name,
		Namespace:       namespace,
		UID:             types.UID(uid),
		ResourceVersion: resourceVersion,
		Labels: map[string]string{
			v1alpha1.CopiedLabelKey: "from",
		},
		Annotations: map[string]string{
			operatorsv1.OperatorGroupAnnotationKey:          "operator-group",
			operatorsv1.OperatorGroupNamespaceAnnotationKey: "from",
		},
	}
}

func TestCopyToNamespaceAvoidsWritesWhenCachedHashesAreMissing(t *testing.T) {
	gvr := v1alpha1.SchemeGroupVersion.WithResource("clusterserviceversions")
	prototype := &v1alpha1.ClusterServiceVersion{
		ObjectMeta: metav1.ObjectMeta{
			Name: "name",
			Labels: map[string]string{
				v1alpha1.CopiedLabelKey: "from",
			},
			Annotations: map[string]string{
				operatorsv1.OperatorGroupAnnotationKey:          "operator-group",
				operatorsv1.OperatorGroupNamespaceAnnotationKey: "from",
			},
		},
		Spec: v1alpha1.ClusterServiceVersionSpec{
			Replaces: "replacee",
		},
		Status: v1alpha1.ClusterServiceVersionStatus{
			Phase: "succeeded",
		},
	}
	specHash, statusHash, err := copyableCSVHash(prototype)
	require.NoError(t, err)

	live := prototype.DeepCopy()
	live.Namespace = "to"
	live.UID = "uid"
	live.ResourceVersion = "42"

	existing := live.DeepCopy()
	existing.Spec = v1alpha1.ClusterServiceVersionSpec{}
	existing.Status = v1alpha1.ClusterServiceVersionStatus{}
	existing.Annotations = map[string]string{
		operatorsv1.OperatorGroupAnnotationKey:          live.Annotations[operatorsv1.OperatorGroupAnnotationKey],
		operatorsv1.OperatorGroupNamespaceAnnotationKey: live.Annotations[operatorsv1.OperatorGroupNamespaceAnnotationKey],
	}

	lister := &operatorlisterfakes.FakeOperatorLister{}
	v1alpha1lister := &operatorlisterfakes.FakeOperatorsV1alpha1Lister{}
	lister.OperatorsV1alpha1Returns(v1alpha1lister)
	v1alpha1lister.ClusterServiceVersionListerReturns(FakeClusterServiceVersionLister{existing})

	logger, _ := test.NewNullLogger()
	//nolint:staticcheck // SA1019: NewClientset not available until apply configurations are generated
	client := fake.NewSimpleClientset(live)
	operator := &Operator{
		copiedCSVLister: v1alpha1lister.ClusterServiceVersionLister(),
		client:          client,
		logger:          logger,
	}

	result, err := operator.copyToNamespace(prototype.DeepCopy(), "from", "to", specHash, statusHash)
	require.NoError(t, err)
	assert.Equal(t, copiedCSVMetadata(live), result)
	assert.Equal(t, []ktesting.Action{ktesting.NewGetAction(gvr, "to", "name")}, client.Actions())

	client.ClearActions()
	result, err = operator.copyToNamespace(prototype.DeepCopy(), "from", "to", specHash, statusHash)
	require.NoError(t, err)
	assert.Equal(t, copiedCSVMetadata(live), result)
	assert.Equal(t, []ktesting.Action{ktesting.NewGetAction(gvr, "to", "name")}, client.Actions())
}

func TestCopyToNamespaceUpdatesLiveDriftWhenCachedHashesAreMissing(t *testing.T) {
	gvr := v1alpha1.SchemeGroupVersion.WithResource("clusterserviceversions")
	prototype := &v1alpha1.ClusterServiceVersion{
		ObjectMeta: copiedCSVTestMetadata("name", "", "", ""),
		Spec: v1alpha1.ClusterServiceVersionSpec{
			Replaces: "replacee",
		},
		Status: v1alpha1.ClusterServiceVersionStatus{
			Phase: "succeeded",
		},
	}
	specHash, statusHash, err := copyableCSVHash(prototype)
	require.NoError(t, err)

	live := prototype.DeepCopy()
	live.Namespace = "to"
	live.UID = "uid"
	live.ResourceVersion = "43"
	live.Spec.Replaces = "replacee-old"

	existing := live.DeepCopy()
	existing.ResourceVersion = "42"
	existing.Spec = v1alpha1.ClusterServiceVersionSpec{}
	existing.Status = v1alpha1.ClusterServiceVersionStatus{}
	existing.Annotations = map[string]string{
		operatorsv1.OperatorGroupAnnotationKey:          live.Annotations[operatorsv1.OperatorGroupAnnotationKey],
		operatorsv1.OperatorGroupNamespaceAnnotationKey: live.Annotations[operatorsv1.OperatorGroupNamespaceAnnotationKey],
	}

	lister := &operatorlisterfakes.FakeOperatorLister{}
	v1alpha1lister := &operatorlisterfakes.FakeOperatorsV1alpha1Lister{}
	lister.OperatorsV1alpha1Returns(v1alpha1lister)
	v1alpha1lister.ClusterServiceVersionListerReturns(FakeClusterServiceVersionLister{existing})

	logger, _ := test.NewNullLogger()
	//nolint:staticcheck // SA1019: NewClientset not available until apply configurations are generated
	client := fake.NewSimpleClientset(live)
	operator := &Operator{
		copiedCSVLister: v1alpha1lister.ClusterServiceVersionLister(),
		client:          client,
		logger:          logger,
	}

	result, err := operator.copyToNamespace(prototype.DeepCopy(), "from", "to", specHash, statusHash)
	require.NoError(t, err)
	assert.Equal(t, copiedCSVMetadata(live), result)
	expectedUpdate := prototype.DeepCopy()
	expectedUpdate.Namespace = live.Namespace
	expectedUpdate.UID = live.UID
	expectedUpdate.ResourceVersion = live.ResourceVersion
	assert.Equal(t, []ktesting.Action{
		ktesting.NewGetAction(gvr, "to", "name"),
		ktesting.NewUpdateAction(gvr, "to", expectedUpdate),
	}, client.Actions())
}

func TestCopyToNamespaceRejectsReplacedLiveCSV(t *testing.T) {
	gvr := v1alpha1.SchemeGroupVersion.WithResource("clusterserviceversions")
	prototype := &v1alpha1.ClusterServiceVersion{
		ObjectMeta: copiedCSVTestMetadata("name", "", "", ""),
		Spec: v1alpha1.ClusterServiceVersionSpec{
			Replaces: "replacee",
		},
		Status: v1alpha1.ClusterServiceVersionStatus{
			Phase: "succeeded",
		},
	}
	specHash, statusHash, err := copyableCSVHash(prototype)
	require.NoError(t, err)

	for _, tc := range []struct {
		name   string
		mutate func(*v1alpha1.ClusterServiceVersion)
	}{
		{
			name: "UID differs",
			mutate: func(live *v1alpha1.ClusterServiceVersion) {
				live.UID = "replacement-uid"
			},
		},
		{
			name: "copied-from label differs",
			mutate: func(live *v1alpha1.ClusterServiceVersion) {
				live.Labels[v1alpha1.CopiedLabelKey] = "other-from"
			},
		},
		{
			name: "operator group namespace differs",
			mutate: func(live *v1alpha1.ClusterServiceVersion) {
				live.Annotations[operatorsv1.OperatorGroupNamespaceAnnotationKey] = "other-from"
			},
		},
		{
			name: "operator group differs",
			mutate: func(live *v1alpha1.ClusterServiceVersion) {
				live.Annotations[operatorsv1.OperatorGroupAnnotationKey] = "other-operator-group"
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			existing := &v1alpha1.ClusterServiceVersion{
				ObjectMeta: copiedCSVTestMetadata("name", "to", "cached-uid", "42"),
			}
			live := prototype.DeepCopy()
			live.Namespace = "to"
			live.UID = "cached-uid"
			live.ResourceVersion = "43"
			tc.mutate(live)

			lister := &operatorlisterfakes.FakeOperatorLister{}
			v1alpha1lister := &operatorlisterfakes.FakeOperatorsV1alpha1Lister{}
			lister.OperatorsV1alpha1Returns(v1alpha1lister)
			v1alpha1lister.ClusterServiceVersionListerReturns(FakeClusterServiceVersionLister{existing})

			logger, _ := test.NewNullLogger()
			client := fake.NewSimpleClientset(live)
			operator := &Operator{
				copiedCSVLister: v1alpha1lister.ClusterServiceVersionLister(),
				client:          client,
				logger:          logger,
			}

			result, err := operator.copyToNamespace(prototype.DeepCopy(), "from", "to", specHash, statusHash)
			require.Nil(t, result)
			require.Error(t, err)
			assert.True(t, stderrors.Is(err, errLiveCopyReplaced))
			assert.Equal(t, []ktesting.Action{ktesting.NewGetAction(gvr, "to", "name")}, client.Actions())
		})
	}
}

type FakeClusterServiceVersionLister []*v1alpha1.ClusterServiceVersion

func (l FakeClusterServiceVersionLister) List(selector labels.Selector) ([]*v1alpha1.ClusterServiceVersion, error) {
	var result []*v1alpha1.ClusterServiceVersion
	for _, csv := range l {
		if !selector.Matches(labels.Set(csv.GetLabels())) {
			continue
		}
		result = append(result, csv)
	}
	return result, nil
}

func (l FakeClusterServiceVersionLister) ClusterServiceVersions(namespace string) listersv1alpha1.ClusterServiceVersionNamespaceLister {
	var filtered []*v1alpha1.ClusterServiceVersion
	for _, csv := range l {
		if csv.GetNamespace() != namespace {
			continue
		}
		filtered = append(filtered, csv)
	}
	return FakeClusterServiceVersionLister(filtered)
}

func (l FakeClusterServiceVersionLister) Get(name string) (*v1alpha1.ClusterServiceVersion, error) {
	for _, csv := range l {
		if csv.GetName() == name {
			return csv, nil
		}
	}
	return nil, apierrors.NewNotFound(v1alpha1.Resource("clusterserviceversion"), name)
}

var (
	_ listersv1alpha1.ClusterServiceVersionLister          = FakeClusterServiceVersionLister{}
	_ listersv1alpha1.ClusterServiceVersionNamespaceLister = FakeClusterServiceVersionLister{}
)

func TestCSVCopyPrototype(t *testing.T) {
	src := v1alpha1.ClusterServiceVersion{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "name",
			Namespace: "foo",
			Annotations: map[string]string{
				"olm.targetNamespaces":                             "a,b,c",
				"kubectl.kubernetes.io/last-applied-configuration": "{}",
				"preserved": "yes",
			},
			Labels: map[string]string{
				"operators.coreos.com/foo": "",
				"operators.coreos.com/bar": "",
				"untouched":                "fine",
			},
		},
	}
	var dst v1alpha1.ClusterServiceVersion
	csvCopyPrototype(&src, &dst)
	assert.Equal(t, v1alpha1.ClusterServiceVersion{
		ObjectMeta: metav1.ObjectMeta{
			Name: "name",
			Annotations: map[string]string{
				"preserved": "yes",
			},
			Labels: map[string]string{
				"untouched":      "fine",
				"olm.copiedFrom": "foo",
			},
		},
		Status: v1alpha1.ClusterServiceVersionStatus{
			Message: "The operator is running in foo but is managing this namespace",
			Reason:  v1alpha1.CSVReasonCopied,
		},
	}, dst)
}

func TestCopyableCSVHashIgnoresUnmanagedMetadata(t *testing.T) {
	base := &v1alpha1.ClusterServiceVersion{
		ObjectMeta: metav1.ObjectMeta{
			Name: "name",
			Labels: map[string]string{
				v1alpha1.CopiedLabelKey:    "operator-namespace",
				install.OLMManagedLabelKey: install.OLMManagedLabelValue,
			},
			Annotations: map[string]string{
				operatorsv1.OperatorGroupAnnotationKey:          "operator-group",
				operatorsv1.OperatorGroupNamespaceAnnotationKey: "operator-namespace",
			},
		},
		Spec: v1alpha1.ClusterServiceVersionSpec{
			Replaces: "replacee",
		},
		Status: v1alpha1.ClusterServiceVersionStatus{
			Phase: "succeeded",
		},
	}
	baseHash, baseStatusHash, err := copyableCSVHash(base)
	require.NoError(t, err)

	withInjectedMetadata := base.DeepCopy()
	withInjectedMetadata.Labels["example.com/injected"] = "label"
	withInjectedMetadata.Annotations["example.com/injected"] = "annotation"
	injectedHash, injectedStatusHash, err := copyableCSVHash(withInjectedMetadata)
	require.NoError(t, err)
	assert.Equal(t, baseHash, injectedHash)
	assert.Equal(t, baseStatusHash, injectedStatusHash)

	withManagedMetadataChange := base.DeepCopy()
	withManagedMetadataChange.Annotations[operatorsv1.OperatorGroupAnnotationKey] = "other-operator-group"
	changedHash, _, err := copyableCSVHash(withManagedMetadataChange)
	require.NoError(t, err)
	assert.NotEqual(t, baseHash, changedHash)
}

func TestOperator_getClusterRoleAggregationRule(t *testing.T) {
	tests := []struct {
		name    string
		apis    cache.APISet
		suffix  string
		want    func(*testing.T, *rbacv1.AggregationRule)
		wantErr require.ErrorAssertionFunc
	}{
		{
			name:   "no aggregation rule when no APIs",
			apis:   cache.APISet{},
			suffix: "admin",
			want: func(t *testing.T, rule *rbacv1.AggregationRule) {
				require.Nil(t, rule)
			},
			wantErr: require.NoError,
		},
		{
			name: "ordered selectors in aggregation rule",
			apis: cache.APISet{
				registry.APIKey{Group: "example.com", Version: "v1alpha1", Kind: "Foo"}: {},
				registry.APIKey{Group: "example.com", Version: "v1alpha2", Kind: "Foo"}: {},
				registry.APIKey{Group: "example.com", Version: "v1alpha3", Kind: "Foo"}: {},
				registry.APIKey{Group: "example.com", Version: "v1alpha4", Kind: "Foo"}: {},
				registry.APIKey{Group: "example.com", Version: "v1alpha5", Kind: "Foo"}: {},
				registry.APIKey{Group: "example.com", Version: "v1alpha1", Kind: "Bar"}: {},
				registry.APIKey{Group: "example.com", Version: "v1alpha2", Kind: "Bar"}: {},
				registry.APIKey{Group: "example.com", Version: "v1alpha3", Kind: "Bar"}: {},
				registry.APIKey{Group: "example.com", Version: "v1alpha4", Kind: "Bar"}: {},
				registry.APIKey{Group: "example.com", Version: "v1alpha5", Kind: "Bar"}: {},
			},
			suffix: "admin",
			want: func(t *testing.T, rule *rbacv1.AggregationRule) {
				getOneKey := func(t *testing.T, m map[string]string) string {
					require.Len(t, m, 1)
					for k := range m {
						return k
					}
					t.Fatalf("no keys found in map")
					return ""
				}

				a := getOneKey(t, rule.ClusterRoleSelectors[0].MatchLabels)
				for _, selector := range rule.ClusterRoleSelectors[1:] {
					b := getOneKey(t, selector.MatchLabels)
					require.Lessf(t, a, b, "expected selector match labels keys to be in sorted ascending order")
					a = b
				}
			},
			wantErr: require.NoError,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := &Operator{}
			got, err := a.getClusterRoleAggregationRule(tt.apis, tt.suffix)
			tt.wantErr(t, err)
			tt.want(t, got)
		})
	}
}
