package operatorclient

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	apiregistrationv1 "k8s.io/kube-aggregator/pkg/apis/apiregistration/v1"
)

// CreateAPIService creates the APIService or Updates if it already exists.
func (c *Client) CreateAPIService(ig *apiregistrationv1.APIService) (*apiregistrationv1.APIService, error) {
	createdAS, err := c.ApiregistrationV1Interface().ApiregistrationV1().APIServices().Create(context.TODO(), ig, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return c.UpdateAPIService(ig)
	}
	return createdAS, err
}

// GetAPIService returns the existing APIService.
func (c *Client) GetAPIService(name string) (*apiregistrationv1.APIService, error) {
	return c.ApiregistrationV1Interface().ApiregistrationV1().APIServices().Get(context.TODO(), name, metav1.GetOptions{})
}

// DeleteAPIService deletes the APIService.
func (c *Client) DeleteAPIService(name string, options *metav1.DeleteOptions) error {
	return c.ApiregistrationV1Interface().ApiregistrationV1().APIServices().Delete(context.TODO(), name, *options)
}

// UpdateAPIService will update the given APIService resource.
//
// The update is sent as a strategic merge patch that carries the resourceVersion of the given
// APIService, when set, as a precondition: the apiserver rejects the patch with a conflict error
// if the live APIService changed since the caller read it, so a concurrent write is never
// clobbered. Callers should treat a conflict error as a signal to re-read and retry.
func (c *Client) UpdateAPIService(apiService *apiregistrationv1.APIService) (*apiregistrationv1.APIService, error) {
	klog.V(4).Infof("[UPDATE APIService]: %s", apiService.GetName())
	oldAPIService, err := c.GetAPIService(apiService.GetName())
	if err != nil {
		return nil, err
	}
	// Zero the freshly read resourceVersion before computing the patch so that the patch always
	// carries the resourceVersion of the caller's object, when set, as a precondition. Without
	// this, a two-way patch between two objects that agree on the resourceVersion omits it
	// entirely, and a write that lands between the caller's read and this patch silently
	// overwrites it.
	original := oldAPIService.DeepCopy()
	original.ResourceVersion = ""
	patchBytes, err := createPatch(original, apiService)
	if err != nil {
		return nil, fmt.Errorf("error creating patch for APIService: %v", err)
	}
	return c.ApiregistrationV1Interface().ApiregistrationV1().APIServices().Patch(context.TODO(), apiService.GetName(), types.StrategicMergePatchType, patchBytes, metav1.PatchOptions{})
}
