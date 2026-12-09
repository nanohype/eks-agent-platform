/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

// Package gatewaycontract holds the ModelGateway reconciler to the CRDs of the
// data plane it renders for. The reconciler builds Envoy Gateway, Envoy AI
// Gateway and Gateway API resources as unstructured, so nothing in Go checks a
// rendered field against the CRD that stores it. This suite installs those
// CRDs into a real API server and reconciles a gateway carrying every kind of
// route against them.
//
// testdata/crds holds the CRDs unchanged, as `make gateway-crds` copies them
// out of the Envoy AI Gateway, Envoy Gateway and Gateway API modules at the
// versions the Makefile names. CI runs that target and fails on any difference,
// so moving the data plane to a new version is a change to the Makefile and a
// re-run of the target, and this suite then says whether the reconciler still
// fits.
//
// It is its own envtest environment, not part of the conformance suite, because
// that suite asserts what a cluster without these CRDs does.
package gatewaycontract

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	agentsv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/agents/v1alpha1"
	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
)

var (
	k8sClient client.Client
	scheme    *runtime.Scheme
)

// TestMain boots a real API server holding the operator's CRDs and the data
// plane's. Without the control-plane binaries it skips, as the conformance
// suite does, so `go test ./...` passes on a clean checkout. This suite adds
// too little coverage for the coverage floor to notice it skipping, so CI sets
// REQUIRE_ENVTEST, which turns the skip into a failure.
func TestMain(m *testing.M) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		if os.Getenv("REQUIRE_ENVTEST") != "" {
			fmt.Fprintln(os.Stderr, "gatewaycontract: REQUIRE_ENVTEST is set and KUBEBUILDER_ASSETS is not, so the suite cannot run.")
			os.Exit(1)
		}
		fmt.Fprintln(os.Stderr,
			"gatewaycontract: KUBEBUILDER_ASSETS is unset, so there is no API server to run against — skipping.\n"+
				"Run `make test` instead, which resolves the assets via setup-envtest.")
		os.Exit(0)
	}

	scheme = runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(apiextensionsv1.AddToScheme(scheme))
	utilruntime.Must(platformv1alpha1.AddToScheme(scheme))
	utilruntime.Must(agentsv1alpha1.AddToScheme(scheme))

	testEnv := &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "config", "crd", "bases"),
			filepath.Join("testdata", "crds"),
		},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := testEnv.Start()
	if err != nil {
		panic("envtest start: " + err.Error())
	}
	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		_ = testEnv.Stop()
		panic("client.New: " + err.Error())
	}

	code := m.Run()

	if err := testEnv.Stop(); err != nil {
		println("envtest stop:", err.Error())
	}
	os.Exit(code)
}
