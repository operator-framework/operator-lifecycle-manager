package olm

import (
	"context"
	"fmt"
	"time"

	hashutil "github.com/operator-framework/operator-lifecycle-manager/pkg/lib/kubernetes/pkg/util/hash"
	log "github.com/sirupsen/logrus"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"

	"github.com/operator-framework/api/pkg/operators/v1alpha1"
	"github.com/operator-framework/operator-lifecycle-manager/pkg/controller/certs"
	olmerrors "github.com/operator-framework/operator-lifecycle-manager/pkg/controller/errors"
	"github.com/operator-framework/operator-lifecycle-manager/pkg/controller/install"
	"github.com/operator-framework/operator-lifecycle-manager/pkg/lib/ownerutil"
)

const (
	// Name of packageserver API service
	PackageserverName = "v1.packages.operators.coreos.com"

	// maxDisruptionDuration is the maximum duration we consider pod disruption as "expected"
	// (e.g., during cluster upgrade). Beyond this time, we treat the unavailability as a real failure.
	// This prevents indefinitely waiting for pods that will never recover.
	maxDisruptionDuration = 5 * time.Minute
)

// apiServiceResourceErrorActionable returns true if OLM can do something about any one
// of the apiService errors in errs; otherwise returns false
//
// This method can be used to determine if a CSV in a failed state due to APIService
// issues can resolve them by reinstalling
func (a *Operator) apiServiceResourceErrorActionable(err error) bool {
	filtered := utilerrors.FilterOut(err, func(e error) bool {
		_, unadoptable := e.(olmerrors.UnadoptableError)
		return !unadoptable
	})
	actionable := filtered == nil

	return actionable
}

// checkAPIServiceResources checks if all expected generated resources for the given APIService exist
func (a *Operator) checkAPIServiceResources(csv *v1alpha1.ClusterServiceVersion, hashFunc certs.PEMHash) error {
	logger := log.WithFields(log.Fields{
		"csv":       csv.GetName(),
		"namespace": csv.GetNamespace(),
	})

	errs := []error{}
	for _, desc := range csv.GetOwnedAPIServiceDescriptions() {
		apiServiceName := desc.GetName()
		logger := logger.WithFields(log.Fields{
			"apiservice": apiServiceName,
		})

		apiService, err := a.lister.APIRegistrationV1().APIServiceLister().Get(apiServiceName)
		if err != nil {
			logger.Warnf("could not retrieve generated APIService")
			errs = append(errs, err)
			continue
		}

		// Check if the APIService is adoptable
		adoptable, err := install.IsAPIServiceAdoptable(a.lister, csv, apiService)
		if err != nil {
			logger.WithFields(log.Fields{"obj": "apiService", "labels": apiService.GetLabels()}).Errorf("adoption check failed - %v", err)
			errs = append(errs, err)
			return utilerrors.NewAggregate(errs)
		}

		if !adoptable {
			logger.WithFields(log.Fields{"obj": "apiService", "labels": apiService.GetLabels()}).Errorf("adoption failed")
			err := olmerrors.NewUnadoptableError("", apiServiceName)
			logger.WithError(err).Warn("found unadoptable apiservice")
			errs = append(errs, err)
			return utilerrors.NewAggregate(errs)
		}

		serviceName := install.ServiceName(desc.DeploymentName)
		service, err := a.lister.CoreV1().ServiceLister().Services(csv.GetNamespace()).Get(serviceName)
		if err != nil {
			logger.WithField("service", serviceName).Warnf("could not retrieve generated Service")
			errs = append(errs, err)
			continue
		}

		// Check if the APIService points to the correct service
		if apiService.Spec.Service.Name != serviceName || apiService.Spec.Service.Namespace != csv.GetNamespace() {
			logger.WithFields(log.Fields{"service": apiService.Spec.Service.Name, "serviceNamespace": apiService.Spec.Service.Namespace}).Warnf("APIService service reference mismatch")
			errs = append(errs, fmt.Errorf("found APIService and service reference mismatch"))
			continue
		}

		// Check if CA is Active
		caBundle := apiService.Spec.CABundle
		_, err = certs.PEMToCert(caBundle)
		if err != nil {
			logger.Warnf("could not convert APIService CA bundle to x509 cert")
			errs = append(errs, err)
			continue
		}

		// Check if serving cert is active
		secretName := install.SecretName(serviceName)
		secret, err := a.lister.CoreV1().SecretLister().Secrets(csv.GetNamespace()).Get(secretName)
		if err != nil {
			logger.WithField("secret", secretName).Warnf("could not retrieve generated Secret: %v", err)
			errs = append(errs, err)
			continue
		}
		_, err = certs.PEMToCert(secret.Data["tls.crt"])
		if err != nil {
			logger.Warnf("could not convert serving cert to x509 cert")
			errs = append(errs, err)
			continue
		}

		// Check if CA hash matches expected. The bundle may temporarily
		// contain the CAs of previous rotations; only the current (last) CA
		// is expected to match.
		currentCA, err := install.CurrentCAPEM(caBundle)
		if err != nil {
			logger.Warnf("could not parse APIService CA bundle")
			errs = append(errs, err)
			continue
		}
		caHash := hashFunc(currentCA)
		if hash, ok := secret.GetAnnotations()[install.OLMCAHashAnnotationKey]; !ok || hash != caHash {
			logger.WithField("secret", secretName).Warnf("secret CA cert hash does not match expected")
			errs = append(errs, fmt.Errorf("secret %s CA cert hash does not match expected", secretName))
			continue
		}

		// Ensure the existing Deployment has a matching CA hash annotation
		deployment, err := a.lister.AppsV1().DeploymentLister().Deployments(csv.GetNamespace()).Get(desc.DeploymentName)
		if apierrors.IsNotFound(err) || err != nil {
			logger.WithField("deployment", desc.DeploymentName).Warnf("expected Deployment could not be retrieved")
			errs = append(errs, err)
			continue
		}
		if hash, ok := deployment.Spec.Template.GetAnnotations()[install.OLMCAHashAnnotationKey]; !ok || hash != caHash {
			logger.WithField("deployment", desc.DeploymentName).Warnf("Deployment CA cert hash does not match expected")
			errs = append(errs, fmt.Errorf("deployment %s CA cert hash does not match expected", desc.DeploymentName))
			continue
		}

		// Ensure the Deployment's ServiceAccount exists
		serviceAccountName := deployment.Spec.Template.Spec.ServiceAccountName
		if serviceAccountName == "" {
			serviceAccountName = "default"
		}
		_, err = a.opClient.KubernetesInterface().CoreV1().ServiceAccounts(deployment.GetNamespace()).Get(context.TODO(), serviceAccountName, metav1.GetOptions{})
		if err != nil {
			logger.WithError(err).WithField("serviceaccount", serviceAccountName).Warnf("could not retrieve ServiceAccount")
			errs = append(errs, err)
		}

		if _, err := a.lister.RbacV1().RoleLister().Roles(secret.GetNamespace()).Get(secret.GetName()); err != nil {
			logger.WithError(err).Warnf("could not retrieve role %s/%s", secret.GetNamespace(), secret.GetName())
			errs = append(errs, err)
		}
		if _, err := a.lister.RbacV1().RoleBindingLister().RoleBindings(secret.GetNamespace()).Get(secret.GetName()); err != nil {
			logger.WithError(err).Warnf("could not retrieve role binding %s/%s", secret.GetNamespace(), secret.GetName())
			errs = append(errs, err)
		}
		if _, err := a.lister.RbacV1().ClusterRoleBindingLister().Get(install.AuthDelegatorClusterRoleBindingName(service.GetName())); err != nil {
			logger.WithError(err).Warnf("could not retrieve auth delegator cluster role binding %s", install.AuthDelegatorClusterRoleBindingName(service.GetName()))
			errs = append(errs, err)
		}
		if _, err := a.lister.RbacV1().RoleBindingLister().RoleBindings(install.KubeSystem).Get(install.AuthReaderRoleBindingName(service.GetName())); err != nil {
			logger.WithError(err).Warnf("could not retrieve role binding %s/%s", install.KubeSystem, install.AuthReaderRoleBindingName(service.GetName()))
			errs = append(errs, err)
		}
	}

	return utilerrors.NewAggregate(errs)
}

// isAPIServiceBackendDisrupted checks if the APIService is unavailable due to expected pod disruption
// (e.g., during node reboot or cluster upgrade) rather than an actual failure.
// According to the Progressing condition contract, operators should not report Progressing=True
// only because pods are adjusting to new nodes or rebooting during cluster upgrade.
func (a *Operator) isAPIServiceBackendDisrupted(csv *v1alpha1.ClusterServiceVersion, apiServiceName string) bool {
	// Get the deployment that backs this APIService
	// For most APIServices, the deployment name matches the CSV name or is specified in the CSV

	// Try to find the deployment from the CSV's install strategy
	strategy, err := a.resolver.UnmarshalStrategy(csv.Spec.InstallStrategy)
	if err != nil {
		a.logger.Debugf("Unable to unmarshal strategy for CSV %s: %v", csv.Name, err)
		return false
	}

	strategyDetailsDeployment, ok := strategy.(*v1alpha1.StrategyDetailsDeployment)
	if !ok {
		a.logger.Debugf("CSV %s does not use deployment strategy", csv.Name)
		return false
	}

	// Check each deployment's pods
	// Note: We check all deployments in the CSV rather than trying to identify
	// the specific deployment backing this APIService. This is because:
	// 1. Mapping APIService -> Service -> Deployment requires complex logic
	// 2. During cluster upgrades, all deployments in the CSV are likely affected
	// 3. The time limit and failure detection logic prevents false positives
	for _, deploymentSpec := range strategyDetailsDeployment.DeploymentSpecs {
		deployment, err := a.lister.AppsV1().DeploymentLister().Deployments(csv.Namespace).Get(deploymentSpec.Name)
		if err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			a.logger.Debugf("Error getting deployment %s: %v", deploymentSpec.Name, err)
			continue
		}

		// Check if deployment is being updated or rolling out
		if deployment.Status.UnavailableReplicas > 0 ||
			deployment.Status.UpdatedReplicas < deployment.Status.Replicas {
			a.logger.Debugf("Deployment %s has unavailable replicas, likely due to pod disruption", deploymentSpec.Name)

			// Check pod status to confirm disruption
			selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
			if err != nil {
				a.logger.Debugf("Error parsing deployment selector: %v", err)
				continue
			}

			pods, err := a.lister.CoreV1().PodLister().Pods(csv.Namespace).List(selector)
			if err != nil {
				a.logger.Debugf("Error listing pods: %v", err)
				continue
			}

			// Check if any pod is in expected disruption state
			for _, pod := range pods {
				// Check how long the pod has been in disrupted state
				// If it's been too long, it's likely a real failure, not temporary disruption
				podAge := time.Since(pod.CreationTimestamp.Time)
				if podAge > maxDisruptionDuration {
					a.logger.Debugf("Pod %s has been in disrupted state for %v (exceeds %v) - treating as real failure",
						pod.Name, podAge, maxDisruptionDuration)
					continue
				}

				// Pod is terminating (DeletionTimestamp is set)
				if pod.DeletionTimestamp != nil {
					a.logger.Debugf("Pod %s is terminating - expected disruption", pod.Name)
					return true
				}

				// For pending pods, we need to distinguish between expected disruption
				// (being scheduled/created during node drain) and real failures (ImagePullBackOff, etc.)
				if pod.Status.Phase == corev1.PodPending {
					// Check if this is a real failure vs expected disruption
					isExpectedDisruption := false
					isRealFailure := false

					// Check pod conditions for scheduling issues
					for _, condition := range pod.Status.Conditions {
						if condition.Type == corev1.PodScheduled && condition.Status == corev1.ConditionFalse {
							// If pod has been unschedulable for a while, it's likely a real issue
							// not a temporary disruption from cluster upgrade
							if condition.Reason == "Unschedulable" {
								isRealFailure = true
								a.logger.Debugf("Pod %s is unschedulable - not a temporary disruption", pod.Name)
								break
							}
						}
					}

					// Check container statuses for real failures
					for _, containerStatus := range pod.Status.ContainerStatuses {
						if containerStatus.State.Waiting != nil {
							reason := containerStatus.State.Waiting.Reason
							switch reason {
							case "ContainerCreating", "PodInitializing":
								// These are expected during normal pod startup
								isExpectedDisruption = true
							case "ImagePullBackOff", "ErrImagePull", "CrashLoopBackOff", "CreateContainerConfigError", "InvalidImageName":
								// These are real failures, not temporary disruptions
								isRealFailure = true
								a.logger.Debugf("Pod %s has container error %s - real failure, not disruption", pod.Name, reason)
							}
						}
					}

					// Also check init container statuses
					for _, containerStatus := range pod.Status.InitContainerStatuses {
						if containerStatus.State.Waiting != nil {
							reason := containerStatus.State.Waiting.Reason
							switch reason {
							case "ContainerCreating", "PodInitializing":
								isExpectedDisruption = true
							case "ImagePullBackOff", "ErrImagePull", "CrashLoopBackOff", "CreateContainerConfigError", "InvalidImageName":
								isRealFailure = true
								a.logger.Debugf("Pod %s has init container error %s - real failure, not disruption", pod.Name, reason)
							}
						}
					}

					// If it's a real failure, don't treat it as expected disruption
					if isRealFailure {
						continue
					}

					// If it's in expected disruption state, return true
					if isExpectedDisruption {
						a.logger.Debugf("Pod %s is in expected disruption state", pod.Name)
						return true
					}

					// If pending without clear container status, check if it's just being scheduled
					// This could be normal pod creation during node drain
					if len(pod.Status.ContainerStatuses) == 0 && len(pod.Status.InitContainerStatuses) == 0 {
						a.logger.Debugf("Pod %s is pending without container statuses - likely being scheduled", pod.Name)
						return true
					}
				}

				// Check container statuses for running pods that are restarting
				for _, containerStatus := range pod.Status.ContainerStatuses {
					if containerStatus.State.Waiting != nil {
						reason := containerStatus.State.Waiting.Reason
						switch reason {
						case "ContainerCreating", "PodInitializing":
							a.logger.Debugf("Pod %s container is starting - expected disruption", pod.Name)
							return true
						case "ImagePullBackOff", "ErrImagePull", "CrashLoopBackOff":
							// Real failures - don't treat as disruption
							a.logger.Debugf("Pod %s has container error %s - not treating as disruption", pod.Name, reason)
						}
					}
				}
			}
		}
	}

	return false
}

func (a *Operator) areAPIServicesAvailable(csv *v1alpha1.ClusterServiceVersion) (bool, error) {
	for _, desc := range csv.Spec.APIServiceDefinitions.Owned {
		apiService, err := a.lister.APIRegistrationV1().APIServiceLister().Get(desc.GetName())
		if apierrors.IsNotFound(err) {
			a.logger.Debugf("APIRegistration APIService %s not found", desc.GetName())
			return false, nil
		}

		if err != nil {
			return false, err
		}

		if !install.IsAPIServiceAvailable(apiService) {
			a.logger.Debugf("APIService not available for %s", desc.GetName())

			// Check if this unavailability is due to expected pod disruption
			// If so, we should not immediately mark as failed or trigger Progressing=True
			if a.isAPIServiceBackendDisrupted(csv, desc.GetName()) {
				a.logger.Infof("APIService %s unavailable due to pod disruption (e.g., node reboot), will retry", desc.GetName())
				// Return an error to trigger retry, but don't mark as definitively unavailable
				return false, olmerrors.NewRetryableError(fmt.Errorf("APIService %s temporarily unavailable due to pod disruption", desc.GetName()))
			}

			return false, nil
		}

		if ok, err := a.isGVKRegistered(desc.Group, desc.Version, desc.Kind); !ok || err != nil {
			a.logger.Debugf("%s.%s/%s not registered for %s", desc.Group, desc.Version, desc.Kind, desc.GetName())
			return false, err
		}
	}

	return true, nil
}

// getAPIServiceCABundle returns the CA associated with an API service
func (a *Operator) getAPIServiceCABundle(csv *v1alpha1.ClusterServiceVersion, desc *v1alpha1.APIServiceDescription) ([]byte, error) {
	apiServiceName := desc.GetName()
	apiService, err := a.lister.APIRegistrationV1().APIServiceLister().Get(apiServiceName)

	if err != nil {
		return nil, fmt.Errorf("could not retrieve generated APIService: %v", err)
	}

	if len(apiService.Spec.CABundle) > 0 {
		// The bundle may temporarily contain the CAs of previous rotations;
		// the current CA is the last one.
		return install.CurrentCAPEM(apiService.Spec.CABundle)
	}

	return nil, fmt.Errorf("unable to find CA")
}

// getWebhookCABundle returns the CA associated with a webhook
func (a *Operator) getWebhookCABundle(csv *v1alpha1.ClusterServiceVersion, desc *v1alpha1.WebhookDescription) ([]byte, error) {
	webhookLabels := ownerutil.OwnerLabel(csv, v1alpha1.ClusterServiceVersionKind)
	webhookLabels[install.WebhookDescKey] = desc.GenerateName
	webhookSelector := labels.SelectorFromSet(webhookLabels).String()

	switch desc.Type {
	case v1alpha1.MutatingAdmissionWebhook:
		existingWebhooks, err := a.opClient.KubernetesInterface().AdmissionregistrationV1().MutatingWebhookConfigurations().List(context.TODO(), metav1.ListOptions{LabelSelector: webhookSelector})
		if err != nil {
			return nil, fmt.Errorf("could not retrieve generated MutatingWebhookConfiguration: %v", err)
		}

		if len(existingWebhooks.Items) > 0 {
			// The bundle may temporarily contain the CAs of previous
			// rotations; the current CA is the last one.
			return install.CurrentCAPEM(existingWebhooks.Items[0].Webhooks[0].ClientConfig.CABundle)
		}
	case v1alpha1.ValidatingAdmissionWebhook:
		existingWebhooks, err := a.opClient.KubernetesInterface().AdmissionregistrationV1().ValidatingWebhookConfigurations().List(context.TODO(), metav1.ListOptions{LabelSelector: webhookSelector})
		if err != nil {
			return nil, fmt.Errorf("could not retrieve generated ValidatingWebhookConfiguration: %v", err)
		}

		if len(existingWebhooks.Items) > 0 {
			// The bundle may temporarily contain the CAs of previous
			// rotations; the current CA is the last one.
			return install.CurrentCAPEM(existingWebhooks.Items[0].Webhooks[0].ClientConfig.CABundle)
		}
	case v1alpha1.ConversionWebhook:
		for _, conversionCRD := range desc.ConversionCRDs {
			// check if CRD exists on cluster
			crd, err := a.opClient.ApiextensionsInterface().ApiextensionsV1().CustomResourceDefinitions().Get(context.TODO(), conversionCRD, metav1.GetOptions{})
			if err != nil {
				continue
			}
			if crd.Spec.Conversion == nil || crd.Spec.Conversion.Webhook == nil || crd.Spec.Conversion.Webhook.ClientConfig == nil || crd.Spec.Conversion.Webhook.ClientConfig.CABundle == nil {
				continue
			}

			return install.CurrentCAPEM(crd.Spec.Conversion.Webhook.ClientConfig.CABundle)
		}
	}

	return nil, fmt.Errorf("unable to find CA")
}

// finalizeCABundles completes any in-flight phased CA rotations for the CSV's
// cert resources. When OLM rotates a CA it appends the new CA to the CABundle
// so that pods serving certificates signed by either CA remain trusted while
// the deployment rolls out onto the rotated key material. Once that rollout
// has completed, the previously trusted CAs are dropped so that only the
// current CA remains trusted.
func (a *Operator) finalizeCABundles(csv *v1alpha1.ClusterServiceVersion) error {
	for _, desc := range csv.GetOwnedAPIServiceDescriptions() {
		apiService, err := a.lister.APIRegistrationV1().APIServiceLister().Get(desc.GetName())
		if err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		if !install.HasMultipleCAPEMs(apiService.Spec.CABundle) {
			continue
		}
		apiService = apiService.DeepCopy()
		if err := a.collapseCABundle(csv, desc.DeploymentName, apiService.Spec.CABundle, func(current []byte) error {
			apiService.Spec.CABundle = current
			_, err := a.opClient.UpdateAPIService(apiService)
			return err
		}); err != nil {
			return err
		}
	}

	for i := range csv.Spec.WebhookDefinitions {
		if err := a.finalizeWebhookCABundles(csv, &csv.Spec.WebhookDefinitions[i]); err != nil {
			return err
		}
	}
	return nil
}

// finalizeWebhookCABundles collapses the CABundles of the webhook
// configurations and conversion CRDs generated for the webhook description
// once the deployment serving the rotated certificate has finished rolling
// out.
func (a *Operator) finalizeWebhookCABundles(csv *v1alpha1.ClusterServiceVersion, desc *v1alpha1.WebhookDescription) error {
	webhookLabels := ownerutil.OwnerLabel(csv, v1alpha1.ClusterServiceVersionKind)
	webhookLabels[install.WebhookDescKey] = desc.GenerateName
	webhookSelector := labels.SelectorFromSet(webhookLabels).String()

	switch desc.Type {
	case v1alpha1.MutatingAdmissionWebhook:
		existingWebhooks, err := a.opClient.KubernetesInterface().AdmissionregistrationV1().MutatingWebhookConfigurations().List(context.TODO(), metav1.ListOptions{LabelSelector: webhookSelector})
		if err != nil {
			return fmt.Errorf("could not retrieve generated MutatingWebhookConfiguration: %v", err)
		}
		for i := range existingWebhooks.Items {
			webhook := existingWebhooks.Items[i].DeepCopy()
			if len(webhook.Webhooks) == 0 || !install.HasMultipleCAPEMs(webhook.Webhooks[0].ClientConfig.CABundle) {
				continue
			}
			if err := a.collapseCABundle(csv, desc.DeploymentName, webhook.Webhooks[0].ClientConfig.CABundle, func(current []byte) error {
				webhook.Webhooks[0].ClientConfig.CABundle = current
				_, err := a.opClient.KubernetesInterface().AdmissionregistrationV1().MutatingWebhookConfigurations().Update(context.TODO(), webhook, metav1.UpdateOptions{})
				return err
			}); err != nil {
				return err
			}
		}
	case v1alpha1.ValidatingAdmissionWebhook:
		existingWebhooks, err := a.opClient.KubernetesInterface().AdmissionregistrationV1().ValidatingWebhookConfigurations().List(context.TODO(), metav1.ListOptions{LabelSelector: webhookSelector})
		if err != nil {
			return fmt.Errorf("could not retrieve generated ValidatingWebhookConfiguration: %v", err)
		}
		for i := range existingWebhooks.Items {
			webhook := existingWebhooks.Items[i].DeepCopy()
			if len(webhook.Webhooks) == 0 || !install.HasMultipleCAPEMs(webhook.Webhooks[0].ClientConfig.CABundle) {
				continue
			}
			if err := a.collapseCABundle(csv, desc.DeploymentName, webhook.Webhooks[0].ClientConfig.CABundle, func(current []byte) error {
				webhook.Webhooks[0].ClientConfig.CABundle = current
				_, err := a.opClient.KubernetesInterface().AdmissionregistrationV1().ValidatingWebhookConfigurations().Update(context.TODO(), webhook, metav1.UpdateOptions{})
				return err
			}); err != nil {
				return err
			}
		}
	case v1alpha1.ConversionWebhook:
		for _, conversionCRD := range desc.ConversionCRDs {
			crd, err := a.opClient.ApiextensionsInterface().ApiextensionsV1().CustomResourceDefinitions().Get(context.TODO(), conversionCRD, metav1.GetOptions{})
			if err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return err
			}
			if crd.Spec.Conversion == nil || crd.Spec.Conversion.Webhook == nil || crd.Spec.Conversion.Webhook.ClientConfig == nil {
				continue
			}
			if !install.HasMultipleCAPEMs(crd.Spec.Conversion.Webhook.ClientConfig.CABundle) {
				continue
			}
			if err := a.collapseCABundle(csv, desc.DeploymentName, crd.Spec.Conversion.Webhook.ClientConfig.CABundle, func(current []byte) error {
				crd.Spec.Conversion.Webhook.ClientConfig.CABundle = current
				_, err := a.opClient.ApiextensionsInterface().ApiextensionsV1().CustomResourceDefinitions().Update(context.TODO(), crd, metav1.UpdateOptions{})
				return err
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// collapseCABundle drops all but the current (last) CA from the bundle once
// the deployment serving the rotated certificate has finished rolling out.
func (a *Operator) collapseCABundle(csv *v1alpha1.ClusterServiceVersion, deploymentName string, bundle []byte, collapse func(current []byte) error) error {
	current, err := install.CurrentCAPEM(bundle)
	if err != nil {
		return err
	}
	deployment, err := a.lister.AppsV1().DeploymentLister().Deployments(csv.GetNamespace()).Get(deploymentName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	// Only collapse once the deployment is serving the current CA. The
	// informer cache may still show the revision from before the rotation
	// that appended the current CA, with the steady status of a previously
	// completed rollout; collapsing then would drop a CA that the pods of
	// the in-flight rollout still serve.
	if hash, ok := deployment.Spec.Template.GetAnnotations()[install.OLMCAHashAnnotationKey]; !ok || hash != certs.PEMSHA256(current) {
		return nil
	}
	// Keep trusting the previous CAs until the rollout that serves the
	// current CA has completed. A stalled rollout also keeps them trusted:
	// the deployment's status keeps the CSV unhealthy and the collapse is
	// retried on later syncs.
	if _, done, err := install.DeploymentStatus(deployment); err != nil || !done {
		return nil
	}
	return collapse(current)
}

// updateDeploymentSpecsWithAPIServiceData transforms an install strategy to include information about apiservices
// it is used in generating hashes for deployment specs to know when something in the spec has changed,
// but duplicates a lot of installAPIServiceRequirements and should be refactored.
func (a *Operator) updateDeploymentSpecsWithAPIServiceData(csv *v1alpha1.ClusterServiceVersion, strategy install.Strategy) (install.Strategy, error) {
	// Assume the strategy is for a deployment
	strategyDetailsDeployment, ok := strategy.(*v1alpha1.StrategyDetailsDeployment)
	if !ok {
		return nil, fmt.Errorf("unsupported InstallStrategy type")
	}

	// Return early if there are no owned APIServices
	if !csv.HasCAResources() {
		return strategyDetailsDeployment, nil
	}

	depSpecs := make(map[string]appsv1.DeploymentSpec)
	for _, sddSpec := range strategyDetailsDeployment.DeploymentSpecs {
		depSpecs[sddSpec.Name] = sddSpec.Spec
	}

	for _, desc := range csv.Spec.APIServiceDefinitions.Owned {
		caBundle, err := a.getAPIServiceCABundle(csv, &desc)
		if err != nil {
			return nil, fmt.Errorf("could not retrieve caBundle for owned APIServices %s: %v", fmt.Sprintf("%s.%s", desc.Version, desc.Group), err)
		}
		caHash := certs.PEMSHA256(caBundle)

		depSpec, ok := depSpecs[desc.DeploymentName]
		if !ok {
			return nil, fmt.Errorf("strategyDetailsDeployment is missing deployment %s for owned APIServices %s", desc.DeploymentName, fmt.Sprintf("%s.%s", desc.Version, desc.Group))
		}

		if depSpec.Template.Spec.ServiceAccountName == "" {
			depSpec.Template.Spec.ServiceAccountName = "default"
		}

		// Update deployment with secret volume mount.
		secret, err := a.lister.CoreV1().SecretLister().Secrets(csv.GetNamespace()).Get(install.SecretName(install.ServiceName(desc.DeploymentName)))
		if err != nil {
			return nil, fmt.Errorf("unable to get secret %s", install.SecretName(install.ServiceName(desc.DeploymentName)))
		}

		install.AddDefaultCertVolumeAndVolumeMounts(&depSpec, secret.GetName())
		install.SetCAAnnotation(&depSpec, caHash)
		depSpecs[desc.DeploymentName] = depSpec
	}

	for _, desc := range csv.Spec.WebhookDefinitions {
		caBundle, err := a.getWebhookCABundle(csv, &desc)
		if err != nil {
			return nil, fmt.Errorf("could not retrieve caBundle for WebhookDescription %s: %v", desc.GenerateName, err)
		}
		caHash := certs.PEMSHA256(caBundle)

		depSpec, ok := depSpecs[desc.DeploymentName]
		if !ok {
			return nil, fmt.Errorf("strategyDetailsDeployment is missing deployment %s for WebhookDescription %s", desc.DeploymentName, desc.GenerateName)
		}

		if depSpec.Template.Spec.ServiceAccountName == "" {
			depSpec.Template.Spec.ServiceAccountName = "default"
		}

		// Update deployment with secret volume mount.
		secret, err := a.lister.CoreV1().SecretLister().Secrets(csv.GetNamespace()).Get(install.SecretName(install.ServiceName(desc.DeploymentName)))
		if err != nil {
			return nil, fmt.Errorf("unable to get secret %s", install.SecretName(install.ServiceName(desc.DeploymentName)))
		}
		install.AddDefaultCertVolumeAndVolumeMounts(&depSpec, secret.GetName())

		install.SetCAAnnotation(&depSpec, caHash)
		depSpecs[desc.DeploymentName] = depSpec
	}

	// Replace all matching DeploymentSpecs in the strategy
	for i, sddSpec := range strategyDetailsDeployment.DeploymentSpecs {
		if depSpec, ok := depSpecs[sddSpec.Name]; ok {
			strategyDetailsDeployment.DeploymentSpecs[i].Spec = depSpec
		}
	}
	return strategyDetailsDeployment, nil
}

func (a *Operator) cleanUpRemovedWebhooks(csv *v1alpha1.ClusterServiceVersion) error {
	webhookLabels := ownerutil.OwnerLabel(csv, v1alpha1.ClusterServiceVersionKind)
	webhookSelector := labels.SelectorFromSet(webhookLabels).String()

	csvWebhookGenerateNames := make(map[string]struct{}, len(csv.Spec.WebhookDefinitions))
	for _, webhook := range csv.Spec.WebhookDefinitions {
		csvWebhookGenerateNames[webhook.GenerateName] = struct{}{}
	}

	// Delete unknown ValidatingWebhooksConfigurations owned by the CSV
	validatingWebhookConfigurationList, err := a.opClient.KubernetesInterface().AdmissionregistrationV1().ValidatingWebhookConfigurations().List(context.TODO(), metav1.ListOptions{LabelSelector: webhookSelector})
	if err != nil {
		return err
	}
	for _, webhook := range validatingWebhookConfigurationList.Items {
		webhookGenerateNameLabel, ok := webhook.GetLabels()[install.WebhookDescKey]
		if !ok {
			return fmt.Errorf("validatingWebhookConfiguration %s does not have WebhookDesc key", webhook.Name)
		}
		if _, ok := csvWebhookGenerateNames[webhookGenerateNameLabel]; !ok {
			err = a.opClient.KubernetesInterface().AdmissionregistrationV1().ValidatingWebhookConfigurations().Delete(context.TODO(), webhook.Name, metav1.DeleteOptions{})
			if err != nil && apierrors.IsNotFound(err) {
				return err
			}
		}
	}

	// Delete unknown MutatingWebhooksConfigurations owned by the CSV
	mutatingWebhookConfigurationList, err := a.opClient.KubernetesInterface().AdmissionregistrationV1().MutatingWebhookConfigurations().List(context.TODO(), metav1.ListOptions{LabelSelector: webhookSelector})
	if err != nil {
		return err
	}
	for _, webhook := range mutatingWebhookConfigurationList.Items {
		webhookGenerateNameLabel, ok := webhook.GetLabels()[install.WebhookDescKey]
		if !ok {
			return fmt.Errorf("mutatingWebhookConfiguration %s does not have WebhookDesc key", webhook.Name)
		}
		if _, ok := csvWebhookGenerateNames[webhookGenerateNameLabel]; !ok {
			err = a.opClient.KubernetesInterface().AdmissionregistrationV1().MutatingWebhookConfigurations().Delete(context.TODO(), webhook.Name, metav1.DeleteOptions{})
			if err != nil && apierrors.IsNotFound(err) {
				return err
			}
		}
	}

	return nil
}

func (a *Operator) areWebhooksAvailable(csv *v1alpha1.ClusterServiceVersion) (bool, error) {
	err := a.cleanUpRemovedWebhooks(csv)
	if err != nil {
		return false, err
	}
	for _, desc := range csv.Spec.WebhookDefinitions {
		// Create Webhook Label Selector
		webhookLabels := ownerutil.OwnerLabel(csv, v1alpha1.ClusterServiceVersionKind)
		webhookLabels[install.WebhookDescKey] = desc.GenerateName
		hash, err := hashutil.DeepHashObject(&desc)
		if err != nil {
			return false, err
		}
		webhookLabels[install.WebhookHashKey] = hash
		webhookSelector := labels.SelectorFromSet(webhookLabels).String()

		webhookCount := 0
		switch desc.Type {
		case v1alpha1.ValidatingAdmissionWebhook:
			webhookList, err := a.opClient.KubernetesInterface().AdmissionregistrationV1().ValidatingWebhookConfigurations().List(context.TODO(), metav1.ListOptions{LabelSelector: webhookSelector})
			if err != nil {
				return false, err
			}
			webhookCount = len(webhookList.Items)
		case v1alpha1.MutatingAdmissionWebhook:
			webhookList, err := a.opClient.KubernetesInterface().AdmissionregistrationV1().MutatingWebhookConfigurations().List(context.TODO(), metav1.ListOptions{LabelSelector: webhookSelector})
			if err != nil {
				return false, err
			}
			webhookCount = len(webhookList.Items)
		case v1alpha1.ConversionWebhook:
			for _, conversionCRD := range desc.ConversionCRDs {
				// check if CRD exists on cluster
				crd, err := a.opClient.ApiextensionsInterface().ApiextensionsV1().CustomResourceDefinitions().Get(context.TODO(), conversionCRD, metav1.GetOptions{})
				if err != nil {
					log.Infof("CRD not found %v, error: %s", desc, err.Error())
					return false, err
				}

				if crd.Spec.Conversion == nil || crd.Spec.Conversion.Strategy != "Webhook" || crd.Spec.Conversion.Webhook == nil || crd.Spec.Conversion.Webhook.ClientConfig == nil || crd.Spec.Conversion.Webhook.ClientConfig.CABundle == nil {
					return false, fmt.Errorf("conversionWebhook not ready")
				}
				webhookCount++
			}
		}
		if webhookCount == 0 {
			return false, nil
		}
	}
	return true, nil
}
