package operatorclient

import (
	"fmt"
	"os"
	"testing"

	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

var envtestConfig *rest.Config

// TestMain starts the local apiserver and etcd that the tests in this package run against.
// The control plane binaries are located via KUBEBUILDER_ASSETS, which `make unit` provides
// through setup-envtest.
func TestMain(m *testing.M) {
	testEnv := &envtest.Environment{}
	config, err := testEnv.Start()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to start envtest environment: %v\n", err)
		os.Exit(1)
	}
	envtestConfig = config

	code := m.Run()

	if err := testEnv.Stop(); err != nil {
		fmt.Fprintf(os.Stderr, "failed to stop envtest environment: %v\n", err)
		os.Exit(1)
	}
	os.Exit(code)
}
