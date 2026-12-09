package e2e

import (
	"bytes"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/blang/semver/v4"
	opver "github.com/operator-framework/api/pkg/lib/version"
	operatorsv1alpha1 "github.com/operator-framework/api/pkg/operators/v1alpha1"
	"github.com/operator-framework/operator-lifecycle-manager/pkg/controller/registry"
	"github.com/operator-framework/operator-registry/v2/alpha/declcfg"
)

func TestComposeFBCCopiesChannelSkips(t *testing.T) {
	skips := make([]string, 1, 8)
	skips[0] = "existing"
	head := newBoundaryTestCSV("head", "pkg", "")
	head.Spec.Skips = skips
	oldA := newBoundaryTestCSV("old-a", "pkg", "")
	oldB := newBoundaryTestCSV("old-b", "pkg", "")
	manifests := []registry.PackageManifest{
		{PackageName: "pkg", DefaultChannelName: "a", Channels: []registry.PackageChannel{{Name: "a", CurrentCSVName: "old-a"}}},
		{PackageName: "pkg", DefaultChannelName: "a", Channels: []registry.PackageChannel{{Name: "a", CurrentCSVName: "head"}}},
		{PackageName: "pkg", DefaultChannelName: "a", Channels: []registry.PackageChannel{{Name: "b", CurrentCSVName: "old-b"}}},
		{PackageName: "pkg", DefaultChannelName: "a", Channels: []registry.PackageChannel{{Name: "b", CurrentCSVName: "head"}}},
	}
	cfg, err := declcfg.LoadReader(bytes.NewReader(composeFBC(manifests, nil, []operatorsv1alpha1.ClusterServiceVersion{head, oldA, oldB})))
	if err != nil {
		t.Fatal(err)
	}
	for _, ch := range cfg.Channels {
		for _, entry := range ch.Entries {
			if entry.Name != "head" {
				continue
			}
			want := "old-" + ch.Name
			got := strings.Join(entry.Skips, ",")
			if !strings.Contains(got, want) || strings.Contains(got, map[string]string{"a": "old-b", "b": "old-a"}[ch.Name]) {
				t.Errorf("channel %s has wrong skips: %v", ch.Name, entry.Skips)
			}
		}
	}
}

func TestComposeFBCMissingPredecessor(t *testing.T) {
	head := newBoundaryTestCSV("head", "pkg", "absent")
	manifest := registry.PackageManifest{PackageName: "pkg", DefaultChannelName: "stable", Channels: []registry.PackageChannel{{Name: "stable", CurrentCSVName: "head"}}}
	cfg, err := declcfg.LoadReader(bytes.NewReader(composeFBC([]registry.PackageManifest{manifest}, nil, []operatorsv1alpha1.ClusterServiceVersion{head})))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Channels) != 1 || len(cfg.Channels[0].Entries) != 1 || cfg.Channels[0].Entries[0].Replaces != "absent" {
		t.Fatalf("expected only head with its replaces edge, got %+v", cfg.Channels)
	}
	t.Run("missing head", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Fatal("expected missing head to fail")
			}
		}()
		composeFBC([]registry.PackageManifest{manifest}, nil, nil)
	})
}

func TestFailForwardSkipRangeCatalog(t *testing.T) {
	manifests, csvs, err := loadData("v0.3.0-skip-range")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := declcfg.LoadReader(bytes.NewReader(composeFBC(manifests, nil, csvs)))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Channels) != 1 || len(cfg.Channels[0].Entries) != 1 {
		t.Fatalf("expected only the new channel head, got %+v", cfg.Channels)
	}
	entry := cfg.Channels[0].Entries[0]
	if entry.SkipRange != ">=0.1.0 <0.3.0" || len(entry.Skips) != 0 || entry.Replaces != "" {
		t.Fatalf("expected only the skip range as upgrade edge, got %+v", entry)
	}
}

func TestObservedCatalogMarker(t *testing.T) {
	manifests, csvs, err := loadData("v0.1.0", "v0.2.0-invalid-csv", "v0.3.0-replaces-invalid-csv")
	if err != nil {
		t.Fatal(err)
	}
	content, err := observedCatalog(manifests, csvs, "unique marker")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := declcfg.LoadReader(bytes.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Deprecations) != 1 || cfg.Deprecations[0].Package != "test-package" ||
		len(cfg.Deprecations[0].Entries) != 1 || cfg.Deprecations[0].Entries[0].Message != "unique marker" ||
		cfg.Deprecations[0].Entries[0].Reference.Schema != declcfg.SchemaPackage {
		t.Fatalf("expected package deprecation marker, got %+v", cfg.Deprecations)
	}
}

// TestComposeFBCDefaultsSingleChannel pins the legacy default-channel rule:
// a manifest with one channel and no explicit default defaults to that
// channel, so the rendered package keeps a valid default channel.
func TestComposeFBCDefaultsSingleChannel(t *testing.T) {
	manifests := []registry.PackageManifest{{
		PackageName: "defaulted-pkg",
		Channels: []registry.PackageChannel{
			{Name: "stable", CurrentCSVName: "defaulted-pkg.v1.0.0"},
		},
	}}
	csv := newBoundaryTestCSV("defaulted-pkg.v1.0.0", "defaulted-pkg", "")

	cfg, err := declcfg.LoadReader(bytes.NewReader(composeFBC(manifests, nil, []operatorsv1alpha1.ClusterServiceVersion{csv})))
	if err != nil {
		t.Fatalf("failed to parse composed FBC: %v", err)
	}
	if len(cfg.Packages) != 1 {
		t.Fatalf("expected one package, got %d", len(cfg.Packages))
	}
	if cfg.Packages[0].DefaultChannel != "stable" {
		t.Fatalf("expected the sole channel to become the default, got %q", cfg.Packages[0].DefaultChannel)
	}
}

// TestComposeFBCRejectsConflictingFixtures pins the fixture guards: a CSV
// shared as a replaces-target across two packages, and a channel whose
// selected head is itself replaced, both fail loudly instead of rendering
// an invalid catalog.
func TestComposeFBCRejectsConflictingFixtures(t *testing.T) {
	newManifest := func(pkg, head string) registry.PackageManifest {
		return registry.PackageManifest{
			PackageName:        pkg,
			DefaultChannelName: "stable",
			Channels:           []registry.PackageChannel{{Name: "stable", CurrentCSVName: head}},
		}
	}

	t.Run("cross-package shared predecessor", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Fatal("expected composeFBC to fail on a CSV shared across two packages")
			}
		}()
		// a.v2.0.0 and b.v2.0.0 both replace a.v1.0.0.
		csvs := []operatorsv1alpha1.ClusterServiceVersion{
			newBoundaryTestCSV("a.v1.0.0", "a", ""),
			newBoundaryTestCSV("a.v2.0.0", "a", "a.v1.0.0"),
			newBoundaryTestCSV("b.v2.0.0", "b", "a.v1.0.0"),
		}
		composeFBC([]registry.PackageManifest{newManifest("a", "a.v2.0.0"), newManifest("b", "b.v2.0.0")}, nil, csvs)
	})

	t.Run("cyclic replaces chain", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Fatal("expected composeFBC to fail on a cyclic replaces chain")
			}
		}()
		// a.v2.0.0 replaces a.v1.0.0 and vice versa.
		csvs := []operatorsv1alpha1.ClusterServiceVersion{
			newBoundaryTestCSV("a.v1.0.0", "a", "a.v2.0.0"),
			newBoundaryTestCSV("a.v2.0.0", "a", "a.v1.0.0"),
		}
		composeFBC([]registry.PackageManifest{newManifest("a", "a.v2.0.0")}, nil, csvs)
	})
}

func newBoundaryTestCSV(name, pkg, replaces string) operatorsv1alpha1.ClusterServiceVersion {
	return operatorsv1alpha1.ClusterServiceVersion{
		TypeMeta: metav1.TypeMeta{
			Kind:       operatorsv1alpha1.ClusterServiceVersionKind,
			APIVersion: operatorsv1alpha1.ClusterServiceVersionAPIVersion,
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "test-ns",
		},
		Spec: operatorsv1alpha1.ClusterServiceVersionSpec{
			Replaces: replaces,
			Version:  opver.OperatorVersion{Version: semver.MustParse("1.0.0")},
			CustomResourceDefinitions: operatorsv1alpha1.CustomResourceDefinitions{
				Owned: []operatorsv1alpha1.CRDDescription{
					{Name: "foos.olm.test.io", Version: "v1", Kind: "Foo"},
				},
			},
		},
	}
}

// TestOwnedCRDsForCSV pins the owned-CRD matching tiers: an exact
// storage-version match is preferred, and when no CRD's storage version
// matches the owned description, exactly one CRD still serving the owned
// version is accepted (the compatible-schema fixtures move storage to a
// newer version while keeping the owned version served).
func TestOwnedCRDsForCSV(t *testing.T) {
	csv := operatorsv1alpha1.ClusterServiceVersion{
		Spec: operatorsv1alpha1.ClusterServiceVersionSpec{
			CustomResourceDefinitions: operatorsv1alpha1.CustomResourceDefinitions{
				Owned: []operatorsv1alpha1.CRDDescription{
					{Name: "foos.example.com", Version: "v1alpha1", Kind: "Foo"},
				},
			},
		},
	}
	mkCRD := func(storageVersion string, served ...string) apiextensionsv1.CustomResourceDefinition {
		crd := apiextensionsv1.CustomResourceDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: "foos.example.com"},
			Spec:       apiextensionsv1.CustomResourceDefinitionSpec{Group: "example.com"},
		}
		for _, v := range served {
			crd.Spec.Versions = append(crd.Spec.Versions, apiextensionsv1.CustomResourceDefinitionVersion{
				Name: v, Served: true, Storage: v == storageVersion,
			})
		}
		return crd
	}

	t.Run("storage version match", func(t *testing.T) {
		got := ownedCRDsForCSV(csv, []apiextensionsv1.CustomResourceDefinition{mkCRD("v1alpha1", "v1alpha1")})
		if len(got) != 1 {
			t.Fatalf("expected the storage-version match to be included, got %d", len(got))
		}
	})
	t.Run("single serving match when storage moved", func(t *testing.T) {
		got := ownedCRDsForCSV(csv, []apiextensionsv1.CustomResourceDefinition{mkCRD("v1alpha2", "v1alpha1", "v1alpha2")})
		if len(got) != 1 {
			t.Fatalf("expected the CRD serving the owned version to be included, got %d", len(got))
		}
	})
	t.Run("ambiguous serving matches are dropped", func(t *testing.T) {
		got := ownedCRDsForCSV(csv, []apiextensionsv1.CustomResourceDefinition{
			mkCRD("v1alpha2", "v1alpha1", "v1alpha2"),
			mkCRD("v1beta1", "v1alpha1", "v1beta1"),
		})
		if len(got) != 0 {
			t.Fatalf("expected ambiguous same-name candidates to be dropped, got %d", len(got))
		}
	})
	t.Run("name mismatch is dropped", func(t *testing.T) {
		other := mkCRD("v1alpha1", "v1alpha1")
		other.Name = "bars.example.com"
		if got := ownedCRDsForCSV(csv, []apiextensionsv1.CustomResourceDefinition{other}); len(got) != 0 {
			t.Fatalf("expected unrelated CRD to be dropped, got %d", len(got))
		}
	})
}

// TestComposeFBCStopsAtPackageBoundary pins the channel-entry walk's package
// boundary: a replaces edge from one package's head into another package's
// bundle must not pull that bundle into the first package's channel, no
// matter the order the package manifests are declared in. (Order dependence
// was a review finding; heads are now collected before traversal.)
func TestComposeFBCStopsAtPackageBoundary(t *testing.T) {
	newManifest := func(pkg, currentCSV string) registry.PackageManifest {
		return registry.PackageManifest{
			PackageName:        pkg,
			DefaultChannelName: "stable",
			Channels: []registry.PackageChannel{
				{Name: "stable", CurrentCSVName: currentCSV},
			},
		}
	}
	newCSV := func(name, pkg, replaces string) operatorsv1alpha1.ClusterServiceVersion {
		return operatorsv1alpha1.ClusterServiceVersion{
			TypeMeta: metav1.TypeMeta{
				Kind:       operatorsv1alpha1.ClusterServiceVersionKind,
				APIVersion: operatorsv1alpha1.ClusterServiceVersionAPIVersion,
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "test-ns",
			},
			Spec: operatorsv1alpha1.ClusterServiceVersionSpec{
				Replaces: replaces,
				Version:  opver.OperatorVersion{Version: semver.MustParse("1.0.0")},
				CustomResourceDefinitions: operatorsv1alpha1.CustomResourceDefinitions{
					Owned: []operatorsv1alpha1.CRDDescription{
						{Name: "foos.olm.test.io", Version: "v1", Kind: "Foo"},
					},
				},
			},
		}
	}

	// package2.v1.0.0 replaces package1.v1.0.0 — a cross-package edge the
	// legacy fixtures used for the package-switch flow.
	crd := apiextensionsv1.CustomResourceDefinition{
		TypeMeta: metav1.TypeMeta{Kind: "CustomResourceDefinition", APIVersion: "apiextensions.k8s.io/v1"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "foos.olm.test.io",
		},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "olm.test.io",
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Plural: "foos", Singular: "foo", Kind: "Foo", ListKind: "FooList",
			},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{
				{Name: "v1", Served: true, Storage: true},
			},
		},
	}
	csvPackage1 := newCSV("package1.v1.0.0", "package1", "")
	csvPackage2 := newCSV("package2.v1.0.0", "package2", "package1.v1.0.0")
	csvs := []operatorsv1alpha1.ClusterServiceVersion{csvPackage1, csvPackage2}

	for _, order := range []string{"declaring-package-first", "replacing-package-first"} {
		t.Run(order, func(t *testing.T) {
			var manifests []registry.PackageManifest
			if order == "declaring-package-first" {
				manifests = []registry.PackageManifest{newManifest("package1", "package1.v1.0.0"), newManifest("package2", "package2.v1.0.0")}
			} else {
				manifests = []registry.PackageManifest{newManifest("package2", "package2.v1.0.0"), newManifest("package1", "package1.v1.0.0")}
			}

			cfg, err := declcfg.LoadReader(bytes.NewReader(composeFBC(manifests, []apiextensionsv1.CustomResourceDefinition{crd}, csvs)))
			if err != nil {
				t.Fatalf("failed to parse composed FBC: %v", err)
			}

			bundlePackages := map[string]string{}
			for _, b := range cfg.Bundles {
				bundlePackages[b.Name] = b.Package
			}
			for _, ch := range cfg.Channels {
				for _, e := range ch.Entries {
					got, ok := bundlePackages[e.Name]
					if !ok {
						t.Fatalf("channel %s references bundle %q with no olm.bundle entry", ch.Name, e.Name)
					}
					if got != ch.Package {
						t.Errorf("channel %s/%s entry %q resolves to bundle in package %q: channel entries must stay within their package (manifest order %s)", ch.Package, ch.Name, e.Name, got, order)
					}
				}
			}
			// The cross-package replaces edge must survive: the package2
			// head keeps it, and the resolver reads it from there.
			foundEdge := false
			for _, ch := range cfg.Channels {
				if ch.Package != "package2" {
					continue
				}
				for _, e := range ch.Entries {
					if e.Name == "package2.v1.0.0" && e.Replaces == "package1.v1.0.0" {
						foundEdge = true
					}
				}
			}
			if !foundEdge {
				t.Errorf("package2 channel lost the replaces edge onto package1.v1.0.0 (manifest order %s)", order)
			}
		})
	}
}
