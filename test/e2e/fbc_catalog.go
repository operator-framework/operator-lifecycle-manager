package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	k8serror "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/operator-framework/operator-registry/v2/alpha/declcfg"
	"github.com/operator-framework/operator-registry/v2/alpha/property"

	operatorsv1alpha1 "github.com/operator-framework/api/pkg/operators/v1alpha1"
	"github.com/operator-framework/operator-lifecycle-manager/pkg/api/client/clientset/versioned"
	"github.com/operator-framework/operator-lifecycle-manager/pkg/controller/registry"

	"github.com/operator-framework/operator-lifecycle-manager/test/e2e/ctx"
)

// fbcContentLimit bounds the rendered FBC content handed to a MagicCatalog:
// ConfigMaps cannot exceed 1MiB, and the base64-encoded bundle objects
// inflate the embedded CSV and CRD payloads by roughly a third.
const fbcContentLimit = 1024 * 1024

// indexIgnoreValue mirrors the .indexignore entry MagicCatalog writes
// alongside the catalog (test/e2e/magic_catalog.go); its bytes count
// against the ConfigMap's data limit too.
const indexIgnoreValue = "**/\\.\\.*\n"

// crdStorageVersion returns the CRD's served-and-storage version, the same
// derivation newCSV uses for owned CRD descriptions (v1alpha1 fallback
// included).
func crdStorageVersion(crd apiextensionsv1.CustomResourceDefinition) string {
	for _, v := range crd.Spec.Versions {
		if v.Served && v.Storage {
			return v.Name
		}
	}
	return "v1alpha1"
}

// ownedCRDsForCSV returns the CRDs from crds that csv owns. Fixtures can
// carry multiple CRDs with the same name but different storage versions
// (e.g. a CRD schema change across catalog updates), so matching prefers
// an exact storage-version match with the owned CRD description. When no
// CRD's storage version matches — e.g. a replacement CRD that keeps
// serving the owned version while moving storage to a newer one — exactly
// one CRD that still serves an owned version is accepted; more than one
// such candidate stays ambiguous and none is picked, keeping same-name
// fixture CRDs distinct.
func ownedCRDsForCSV(csv operatorsv1alpha1.ClusterServiceVersion, crds []apiextensionsv1.CustomResourceDefinition) []apiextensionsv1.CustomResourceDefinition {
	owned := map[string]map[string]bool{}
	if csv.Spec.CustomResourceDefinitions.Owned != nil {
		for _, desc := range csv.Spec.CustomResourceDefinitions.Owned {
			if owned[desc.Name] == nil {
				owned[desc.Name] = map[string]bool{}
			}
			owned[desc.Name][desc.Version] = true
		}
	}
	byName := map[string][]int{}
	for i, crd := range crds {
		byName[crd.GetName()] = append(byName[crd.GetName()], i)
	}
	include := map[int]bool{}
	for name, versions := range owned {
		candidates := byName[name]
		if len(candidates) == 0 {
			continue
		}
		var storageMatches []int
		for _, i := range candidates {
			if versions[crdStorageVersion(crds[i])] {
				storageMatches = append(storageMatches, i)
			}
		}
		if len(storageMatches) > 0 {
			for _, i := range storageMatches {
				include[i] = true
			}
			continue
		}
		var servingMatches []int
		for _, i := range candidates {
			for _, v := range crds[i].Spec.Versions {
				if v.Served && versions[v.Name] {
					servingMatches = append(servingMatches, i)
					break
				}
			}
		}
		if len(servingMatches) == 1 {
			include[servingMatches[0]] = true
		}
	}
	var matched []apiextensionsv1.CustomResourceDefinition
	for i, crd := range crds {
		if include[i] {
			matched = append(matched, crd)
		}
	}
	return matched
}

// composeFBC renders the FBC content for the given catalog data using the
// operator-registry declcfg types. Bundles carry their CSV and owned CRDs
// inline as olm.bundle.object properties and leave the bundle image empty,
// so no images need to be built or distributed: the resolver consumes the
// served objects directly — the same resolution path the legacy ConfigMap
// catalogs exercised.
func composeFBC(manifests []registry.PackageManifest, crds []apiextensionsv1.CustomResourceDefinition, csvs []operatorsv1alpha1.ClusterServiceVersion) []byte {
	// Assign each CSV to a package by walking every channel's replaces
	// chain from its head — the same membership rule the legacy package
	// manifests used. CSV names do not universally follow a
	// "package.version" convention, so prefix matching is only a fallback.
	pkgOf := csvPackageAssignment(manifests, csvs)
	headPkg := map[string]string{}
	defaultChannel := map[string]string{}
	// Collect every package's channel heads before any traversal: the
	// package-boundary check below must know heads declared later in the
	// manifest slice too, or traversal order alone would decide whether a
	// replaces edge into another package is caught.
	for _, manifest := range manifests {
		for _, channel := range manifest.Channels {
			headPkg[channel.CurrentCSVName] = manifest.PackageName
		}
	}
	// Fixtures can declare the same package more than once (e.g. one
	// manifest per version); merge those declarations and their
	// same-named channels by unioning the entry walks.
	channelEntries := map[string]map[string][]declcfg.ChannelEntry{}
	channelLastHead := map[string]string{}
	var channelOrder []string
	for _, manifest := range manifests {
		if _, ok := defaultChannel[manifest.PackageName]; !ok || defaultChannel[manifest.PackageName] == "" {
			defaultChannel[manifest.PackageName] = manifest.DefaultChannelName
		}
		for _, channel := range manifest.Channels {
			key := manifest.PackageName + "/" + channel.Name
			if channelEntries[key] == nil {
				channelEntries[key] = map[string][]declcfg.ChannelEntry{}
				channelOrder = append(channelOrder, key)
			}
			// Entries follow the replaces chain from the channel head
			// down, mirroring how the legacy package manifest's
			// currentCSV drove channel membership.
			channelLastHead[key] = channel.CurrentCSVName
			seen := map[string]bool{}
			cur := channel.CurrentCSVName
			for cur != "" && !seen[cur] {
				seen[cur] = true
				entry := declcfg.ChannelEntry{Name: cur}
				var next string
				found := false
				for i := range csvs {
					if csvs[i].GetName() == cur {
						found = true
						entry.Replaces = csvs[i].Spec.Replaces
						next = csvs[i].Spec.Replaces
						// The legacy loaders derived skips and skipRange
						// from the CSV spec and annotations; carry them
						// onto the entry.
						entry.Skips = append([]string(nil), csvs[i].Spec.Skips...)
						if csvs[i].Annotations != nil {
							entry.SkipRange = csvs[i].Annotations["olm.skipRange"]
						}
						break
					}
				}
				if !found {
					if cur == channel.CurrentCSVName {
						ginkgo.Fail(fmt.Sprintf("channel %s declares missing head %s", key, cur))
					}
					break
				}
				if existing := channelEntries[key][entry.Name]; len(existing) == 0 {
					channelEntries[key][entry.Name] = []declcfg.ChannelEntry{entry}
				}
				// Stop at package boundaries: a replaces edge into another
				// package's head is a legacy-only shape FBC cannot express.
				if next == cur || (headPkg[next] != "" && headPkg[next] != manifest.PackageName) {
					break
				}
				cur = next
			}
		}
	}

	// A legacy manifest with a single channel and no explicit default
	// defaults to that channel (PackageManifest.GetDefaultChannel); carry
	// the rule over so the rendered package keeps a valid default channel.
	packageChannels := map[string][]string{}
	for _, key := range channelOrder {
		pkg, name, _ := strings.Cut(key, "/")
		packageChannels[pkg] = append(packageChannels[pkg], name)
	}
	for pkg, names := range packageChannels {
		if defaultChannel[pkg] == "" && len(names) == 1 {
			defaultChannel[pkg] = names[0]
		}
	}

	// Every channel entry must resolve to a CSV in the channel's own
	// package: a CSV used as a replaces-target by two packages cannot be
	// expressed in FBC, and the legacy loaders assigned it to exactly one.
	// Fail loudly on the fixture instead of emitting a channel that
	// references another package's bundle.
	for _, key := range channelOrder {
		pkg, _, _ := strings.Cut(key, "/")
		for name := range channelEntries[key] {
			if pkgOf[name] != pkg {
				ginkgo.Fail(fmt.Sprintf("channel %s entry %s is assigned to package %s by the replaces walk; the fixture declares conflicting packages for this CSV", key, name, pkgOf[name]))
			}
		}
	}

	cfg := declcfg.DeclarativeConfig{}
	packagesSeen := map[string]bool{}
	for _, manifest := range manifests {
		if packagesSeen[manifest.PackageName] {
			continue
		}
		packagesSeen[manifest.PackageName] = true
		cfg.Packages = append(cfg.Packages, declcfg.Package{
			Schema:         declcfg.SchemaPackage,
			Name:           manifest.PackageName,
			DefaultChannel: defaultChannel[manifest.PackageName],
		})
	}
	for _, key := range channelOrder {
		pkg, name, _ := strings.Cut(key, "/")
		entries := []declcfg.ChannelEntry{}
		seen := map[string]bool{}
		// Merged declarations can leave several unreplaced heads; FBC
		// allows exactly one. The last-declared head (the legacy
		// currentCSV that won) keeps head status, and every other
		// unreplaced head becomes a skip on it.
		incoming := map[string]bool{}
		for _, es := range channelEntries[key] {
			if es[0].Replaces != "" {
				incoming[es[0].Replaces] = true
			}
			for _, skip := range es[0].Skips {
				incoming[skip] = true
			}
		}
		if lastHead := channelLastHead[key]; lastHead != "" {
			if es := channelEntries[key][lastHead]; len(es) > 0 {
				head := &es[0]
				for other := range channelEntries[key] {
					if other == lastHead || incoming[other] {
						continue
					}
					// The superseded head and everything it replaces
					// join the winner's skips: FBC requires every bundle
					// to be reachable from the single head, and the
					// legacy last-currentCSV-wins semantics are exactly
					// "the old heads are superseded".
					head.Skips = append(head.Skips, other)
					incoming[other] = true
					// The whole replaces chain under the superseded head
					// joins the skips: reachability is judged from the
					// winning head only, so chain membership elsewhere
					// does not rescue a bundle from being stranded.
					chainSeen := map[string]bool{}
					for cur := channelEntries[key][other][0].Replaces; cur != ""; {
						if chainSeen[cur] {
							ginkgo.Fail(fmt.Sprintf("channel %s has a cyclic replaces chain through %s", key, cur))
						}
						chainSeen[cur] = true
						if es := channelEntries[key][cur]; len(es) > 0 {
							head.Skips = append(head.Skips, cur)
							incoming[cur] = true
							cur = es[0].Replaces
						} else {
							break
						}
					}
				}
			}
		}
		// A merged declaration whose selected head is itself replaced by
		// a retained entry cannot be expressed as a valid channel graph:
		// the head would have to skip itself. Legacy fixtures never
		// declare an older currentCSV after a newer one; fail loudly on
		// the fixture instead of emitting an invalid channel.
		if lastHead := channelLastHead[key]; lastHead != "" && incoming[lastHead] {
			ginkgo.Fail(fmt.Sprintf("channel %s selects %s as head, but another retained entry replaces or skips it; the fixture's channel declarations conflict", key, lastHead))
		}
		var walk func(cur string)
		// Emit entries head-first along the replaces chain, then any
		// entries not reachable from the last-declared head (unioned
		// declarations from merged manifests).
		walk = func(cur string) {
			for cur != "" && !seen[cur] {
				seen[cur] = true
				if es := channelEntries[key][cur]; len(es) > 0 {
					entries = append(entries, es[0])
					walk(es[0].Replaces)
				} else {
					cur = ""
				}
			}
		}
		for _, es := range channelEntries[key] {
			walk(es[0].Name)
		}
		for _, es := range channelEntries[key] {
			if !seen[es[0].Name] {
				entries = append(entries, es[0])
			}
		}
		cfg.Channels = append(cfg.Channels, declcfg.Channel{
			Schema:  declcfg.SchemaChannel,
			Name:    name,
			Package: pkg,
			Entries: entries,
		})
	}

	// A bundle that no channel entry references is unreachable: the legacy
	// catalogs carried such bundles invisibly in the database, but opm
	// serve rejects them. Omit them; catalog updates that add their
	// channel make them reachable in later catalog builds.
	inChannel := map[string]bool{}
	for _, key := range channelOrder {
		for _, es := range channelEntries[key] {
			inChannel[es[0].Name] = true
		}
	}

	for i := range csvs {
		csv := &csvs[i]
		if !inChannel[csv.GetName()] {
			continue
		}
		pkg := pkgOf[csv.GetName()]
		props := []property.Property{property.MustBuildPackage(pkg, csv.Spec.Version.String())}
		for _, owned := range csv.Spec.CustomResourceDefinitions.Owned {
			group, _, _ := strings.Cut(owned.Name, ".")
			// owned.Name is "<plural>.<group>"; Cut returns group as the
			// remainder only when a dot separator exists.
			if parts := strings.SplitN(owned.Name, ".", 2); len(parts) == 2 {
				group = parts[1]
			}
			props = append(props, property.MustBuildGVK(group, owned.Version, owned.Kind))
		}
		// Required CRDs become olm.gvk.required properties so the resolver
		// pulls in the bundle that provides them, matching what the legacy
		// catalog loaders derived from the CSV spec.
		for _, required := range csv.Spec.CustomResourceDefinitions.Required {
			group := ""
			if parts := strings.SplitN(required.Name, ".", 2); len(parts) == 2 {
				group = parts[1]
			}
			props = append(props, property.MustBuildGVKRequired(group, required.Version, required.Kind))
		}
		// Embed the bundle objects so the served API carries the CSV (and
		// owned CRD) content inline — the same shape `opm render` produces
		// for registry+v1 bundles. The empty bundle image keeps resolution
		// on the inline path: OLM builds install steps directly from the
		// served objects instead of scheduling an unpack job. The objects
		// must carry TypeMeta: the resolver classifies each served object
		// by its apiVersion and kind, and typed Go structs marshal without
		// them (the legacy ConfigMap loaders set the same fields when
		// serializing).
		csvWithTypeMeta := *csv
		csvWithTypeMeta.TypeMeta = metav1.TypeMeta{
			Kind:       operatorsv1alpha1.ClusterServiceVersionKind,
			APIVersion: operatorsv1alpha1.ClusterServiceVersionAPIVersion,
		}
		if csvJSON, err := json.Marshal(csvWithTypeMeta); err == nil {
			props = append(props, property.MustBuildBundleObject(csvJSON))
		} else {
			ginkgo.Fail(fmt.Sprintf("failed to marshal CSV %s for bundle object: %v", csv.GetName(), err))
		}
		for _, crd := range ownedCRDsForCSV(*csv, crds) {
			crd.TypeMeta = metav1.TypeMeta{
				Kind:       "CustomResourceDefinition",
				APIVersion: "apiextensions.k8s.io/v1",
			}
			if crdJSON, err := json.Marshal(crd); err == nil {
				props = append(props, property.MustBuildBundleObject(crdJSON))
			}
		}
		cfg.Bundles = append(cfg.Bundles, declcfg.Bundle{
			Schema:     declcfg.SchemaBundle,
			Name:       csv.GetName(),
			Package:    pkg,
			Properties: props,
		})
	}

	var buf bytes.Buffer
	if err := declcfg.WriteJSON(cfg, &buf); err != nil {
		ginkgo.Fail(fmt.Sprintf("failed to write FBC content: %v", err))
	}
	return buf.Bytes()
}

// csvPackageAssignment assigns each CSV to a package by walking every
// channel's replaces chain from its head — the same membership rule the
// legacy package manifests used. CSV names do not universally follow a
// "package.version" convention, so prefix matching is only a fallback.
func csvPackageAssignment(manifests []registry.PackageManifest, csvs []operatorsv1alpha1.ClusterServiceVersion) map[string]string {
	pkgOf := map[string]string{}
	// Channel heads belong to the package that declares them.
	headPkg := map[string]string{}
	for _, manifest := range manifests {
		for _, channel := range manifest.Channels {
			headPkg[channel.CurrentCSVName] = manifest.PackageName
		}
	}
	for _, manifest := range manifests {
		for _, channel := range manifest.Channels {
			cur := channel.CurrentCSVName
			for cur != "" {
				if _, done := pkgOf[cur]; done {
					break
				}
				pkgOf[cur] = manifest.PackageName
				next := ""
				for i := range csvs {
					if csvs[i].GetName() == cur {
						next = csvs[i].Spec.Replaces
						break
					}
				}
				// Stop at package boundaries: a replaces edge into another
				// package's head is a legacy-only shape FBC cannot express.
				if next == cur || (headPkg[next] != "" && headPkg[next] != manifest.PackageName) {
					break
				}
				cur = next
			}
		}
	}
	for i := range csvs {
		name := csvs[i].GetName()
		if _, ok := pkgOf[name]; ok {
			continue
		}
		for _, manifest := range manifests {
			if strings.HasPrefix(name, manifest.PackageName+".") || strings.HasPrefix(name, manifest.PackageName+"-") {
				pkgOf[name] = manifest.PackageName
				break
			}
		}
		if _, ok := pkgOf[name]; !ok {
			pkgOf[name] = manifests[0].PackageName
		}
	}
	return pkgOf
}

// buildFBCProvider renders the given catalog data into a file-based catalog
// provider for MagicCatalog deployment, refusing content that would not fit
// a ConfigMap.
func buildFBCProvider(manifests []registry.PackageManifest, crds []apiextensionsv1.CustomResourceDefinition, csvs []operatorsv1alpha1.ClusterServiceVersion) FileBasedCatalogProvider {
	content := composeFBC(manifests, crds, csvs)
	if len(content)+len(indexIgnoreValue) > fbcContentLimit {
		ginkgo.Fail(fmt.Sprintf("rendered FBC content is %d bytes, over the %d byte ConfigMap limit once the .indexignore entry is counted; the catalog fixture must shrink", len(content)+len(indexIgnoreValue), fbcContentLimit))
	}
	provider, err := NewRawFileBasedCatalogProvider(string(content))
	if err != nil {
		ginkgo.Fail(fmt.Sprintf("failed to build FBC provider: %v", err))
	}
	return provider
}

// deployFBCCatalogSource deploys a MagicCatalog — an immutable ConfigMap
// carrying the FBC content, an opm serve pod, a Service, and an address-type
// gRPC CatalogSource — serving the given catalog data with the bundle
// objects inline, and returns the CatalogSource. When priority is non-nil
// it is applied to the CatalogSource at creation, so no subscriber can
// first observe the default priority. A pre-existing CatalogSource of the
// same name is kept as-is (its priority updated when requested), mirroring
// the AlreadyExists tolerance of the legacy helpers.
func deployFBCCatalogSource(crc versioned.Interface, name, namespace string, priority *int, manifests []registry.PackageManifest, crds []apiextensionsv1.CustomResourceDefinition, csvs []operatorsv1alpha1.ClusterServiceVersion) (*operatorsv1alpha1.CatalogSource, error) {
	existing, err := crc.OperatorsV1alpha1().CatalogSources(namespace).Get(context.Background(), name, metav1.GetOptions{})
	if err == nil {
		if priority != nil && existing.Spec.Priority != *priority {
			existing = existing.DeepCopy()
			existing.Spec.Priority = *priority
			return crc.OperatorsV1alpha1().CatalogSources(namespace).Update(context.Background(), existing, metav1.UpdateOptions{})
		}
		return existing, nil
	}
	if !k8serror.IsNotFound(err) {
		return nil, err
	}

	mc := NewMagicCatalog(ctx.Ctx().Client(), namespace, name, buildFBCProvider(manifests, crds, csvs))
	if priority != nil {
		mc.SetPriority(*priority)
	}
	if err := mc.DeployCatalog(context.Background()); err != nil {
		return nil, err
	}
	return crc.OperatorsV1alpha1().CatalogSources(namespace).Get(context.Background(), name, metav1.GetOptions{})
}

// createFBCCatalogSource creates a gRPC CatalogSource backed by a MagicCatalog
// serving FBC content generated from the given catalog data. It is the FBC
// replacement for the legacy internal (ConfigMap) catalog sources.
func createFBCCatalogSource(crc versioned.Interface, name, namespace string, manifests []registry.PackageManifest, crds []apiextensionsv1.CustomResourceDefinition, csvs []operatorsv1alpha1.ClusterServiceVersion) (*operatorsv1alpha1.CatalogSource, error) {
	return deployFBCCatalogSource(crc, name, namespace, nil, manifests, crds, csvs)
}

// updateFBCCatalog replaces the content served by an existing
// MagicCatalog-backed catalog source: the ConfigMap and opm serve pod are
// recycled with the updated FBC content while the Service and CatalogSource
// stay in place, and the connection's return to READY re-invalidates the
// resolver's cached source so subscriptions re-resolve. It is the FBC
// replacement for patching a legacy ConfigMap catalog's data.
func updateFBCCatalog(crc versioned.Interface, catalogSourceName, namespace string, manifests []registry.PackageManifest, crds []apiextensionsv1.CustomResourceDefinition, csvs []operatorsv1alpha1.ClusterServiceVersion) (*operatorsv1alpha1.CatalogSource, error) {
	// The pre-update read is required, not best-effort: its connection
	// timestamp (server clock) is the baseline the post-update wait
	// compares against, and swallowing a read error would silently zero
	// that baseline, letting the old READY status pass the wait.
	existing, err := crc.OperatorsV1alpha1().CatalogSources(namespace).Get(context.Background(), catalogSourceName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	before := time.Time{}
	if existing.Status.GRPCConnectionState != nil {
		before = existing.Status.GRPCConnectionState.LastConnectTime.Time
	}

	// Capture the pod being replaced. The post-update wait requires a
	// different, Ready pod, so neither the old pod reconnecting nor a
	// stale CatalogSource status can satisfy it.
	podName := catalogSourceName + "-pod"
	oldPod := &corev1.Pod{}
	if err := ctx.Ctx().Client().Get(context.Background(), types.NamespacedName{Name: podName, Namespace: namespace}, oldPod); err != nil && !k8serror.IsNotFound(err) {
		return nil, err
	}
	oldPodUID := string(oldPod.UID)

	provider := buildFBCProvider(manifests, crds, csvs)
	mc := NewMagicCatalog(ctx.Ctx().Client(), namespace, catalogSourceName, provider)
	if err := mc.UpdateCatalog(context.Background(), provider); err != nil {
		return nil, err
	}
	if err := waitFor(func() (bool, error) {
		// The replacement pod must be a new pod that passes its grpc
		// readiness probe — i.e. opm is serving the updated ConfigMap.
		pod := &corev1.Pod{}
		if err := ctx.Ctx().Client().Get(context.Background(), types.NamespacedName{Name: podName, Namespace: namespace}, pod); err != nil {
			return false, err
		}
		if string(pod.UID) == oldPodUID || !podIsReady(pod) {
			return false, nil
		}
		// The connection state must be READY with a timestamp after the
		// pre-update connection. A newer timestamp alone does not prove
		// this source reconnected, but combined with the new-pod gate it
		// cannot pass while the old content is still being served.
		catalogSource, err := crc.OperatorsV1alpha1().CatalogSources(namespace).Get(context.Background(), catalogSourceName, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		connState := catalogSource.Status.GRPCConnectionState
		if connState == nil {
			return false, nil
		}
		return connState.LastObservedState == catalogReadyState && connState.LastConnectTime.After(before), nil
	}); err != nil {
		return nil, fmt.Errorf("waiting for catalog source %s/%s to serve the updated catalog: %v", namespace, catalogSourceName, err)
	}
	return crc.OperatorsV1alpha1().CatalogSources(namespace).Get(context.Background(), catalogSourceName, metav1.GetOptions{})
}

// podIsReady reports whether the pod's Ready condition is true.
func podIsReady(pod *corev1.Pod) bool {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// undeployMagicCatalog removes the MagicCatalog resources backing an internal
// catalog source: the CatalogSource, Service, opm serve pod, and ConfigMap.
// It is deliberately not guarded by SKIP_CLEANUP: specs that exercise
// catalog deletion as the behavior under test must delete regardless of the
// debug flag. Deferred cleanups should call cleanupMagicCatalog instead.
func undeployMagicCatalog(namespace, name string) {
	provider, err := NewRawFileBasedCatalogProvider("")
	if err != nil {
		ginkgo.Fail(fmt.Sprintf("failed to build empty FBC provider: %v", err))
	}
	if errs := NewMagicCatalog(ctx.Ctx().Client(), namespace, name, provider).UndeployCatalog(context.Background()); len(errs) > 0 {
		ginkgo.Fail(fmt.Sprintf("failed to undeploy magic catalog %s/%s: %v", namespace, name, errs))
	}
}

// cleanupMagicCatalog is the SKIP_CLEANUP-aware cleanup wrapper around
// undeployMagicCatalog, for use in deferred test cleanup.
func cleanupMagicCatalog(namespace, name string) {
	if env := os.Getenv("SKIP_CLEANUP"); env != "" {
		return
	}
	undeployMagicCatalog(namespace, name)
}
