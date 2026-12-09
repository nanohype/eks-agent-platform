/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package gatewaycontract

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/agents/v1alpha1"
	commonv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/common/v1alpha1"
	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
	"github.com/nanohype/eks-agent-platform/operators/internal/controller"
)

const routeCRD = "aigatewayroutes.aigateway.envoyproxy.io"

// TestEveryRouteFitsTheDataPlaneCRDs reconciles a gateway carrying every kind
// of route against the data plane's CRDs. Every write is strict, so a rendered
// field a CRD does not define, or a value its schema does not admit, fails the
// pass, and a kind with no CRD installed leaves the gateway Pending.
// Provisioning is the API server taking every resource: no Envoy Gateway runs
// here to program the Gateway.
func TestEveryRouteFitsTheDataPlaneCRDs(t *testing.T) {
	ctx := context.Background()
	ref := &agentsv1alpha1.GuardrailRef{Name: "routegr", Version: 7}
	mg := newGateway(ctx, t, []agentsv1alpha1.ModelRouteSpec{
		// InvokeModel: the guardrail in headers, and the caller's own guardrail
		// config removed from the body. Rate-limited, for the traffic policy.
		{Name: "claude", ModelFamily: "anthropic", ModelID: "anthropic.claude-sonnet-4-6-v1:0", GuardrailRef: ref, RateLimit: 60},
		// A cross-region inference profile under the cluster baseline.
		{Name: "cheap", ModelFamily: "anthropic", ModelID: "anthropic.claude-haiku-4-5-v1:0", CrossRegionProfile: "us.anthropic.claude-haiku-4-5-v1:0"},
		// Converse: the guardrail in the body.
		{Name: "nova", ModelFamily: "amazon-nova", ModelID: "amazon.nova-pro-v1:0", GuardrailRef: ref},
		// The routes that carry no guardrail.
		{Name: "embed", ModelFamily: "amazon-titan", ModelID: "amazon.titan-embed-text-v2:0", Task: agentsv1alpha1.RouteTaskEmbeddings},
		{Name: "titan", ModelFamily: "amazon-titan", ModelID: "amazon.titan-embed-text-v2:0"},
		{Name: "oss", ModelSource: agentsv1alpha1.ModelSourceImported, ModelID: "arn:aws:bedrock:us-west-2:123456789012:imported-model/abc123"},
	})

	if err := pass(ctx, mg); err != nil {
		t.Fatalf("the API server refused a rendered resource: %v", err)
	}
	got := fetch(ctx, t, mg)
	if got.Status.Phase != "Provisioning" {
		t.Fatalf("phase %q, want Provisioning; conditions %+v", got.Status.Phase, got.Status.Conditions)
	}

	// What the API server stored keeps every guardrail field the rules carry.
	want := map[string][]string{
		"claude": {"headerMutation", "bodyMutation"},
		"cheap":  {"headerMutation", "bodyMutation"},
		"nova":   {"bodyMutation"},
		"embed":  nil,
		"titan":  nil,
		"oss":    nil,
	}
	for route, ref := range storedBackendRefs(ctx, t, got) {
		var fields []string
		for _, f := range []string{"headerMutation", "bodyMutation"} {
			if _, ok := ref[f]; ok {
				fields = append(fields, f)
			}
		}
		if strings.Join(fields, ",") != strings.Join(want[route], ",") {
			t.Errorf("route %s stored with %v, want %v", route, fields, want[route])
		}
		delete(want, route)
	}
	if len(want) != 0 {
		t.Errorf("routes missing from the stored AIGatewayRoute: %v", want)
	}
}

// TestAConditionMessageOverItsLimitRefusesTheWholeStatusWrite is why the
// operator cuts a condition's message to fit: the API server holds it to 32768
// characters, as every CRD here declares, and refuses a status write carrying
// a longer one whole, the phase and the condition meant to report a failure
// with it. At the limit, the same write is stored.
func TestAConditionMessageOverItsLimitRefusesTheWholeStatusWrite(t *testing.T) {
	ctx := context.Background()
	ref := &agentsv1alpha1.GuardrailRef{Name: "routegr", Version: 7}
	mg := fetch(ctx, t, newGateway(ctx, t, []agentsv1alpha1.ModelRouteSpec{
		{Name: "claude", ModelFamily: "anthropic", ModelID: "anthropic.claude-sonnet-4-6-v1:0", GuardrailRef: ref},
	}))
	write := func(length int) error {
		failed := mg.DeepCopy()
		failed.Status.Phase = "Failed"
		failed.Status.Conditions = []metav1.Condition{{
			Type: "RoutesReconciled", Status: metav1.ConditionFalse, Reason: "ResourceRefused",
			Message: strings.Repeat("x", length), LastTransitionTime: metav1.Now(), ObservedGeneration: mg.Generation,
		}}
		return k8sClient.Status().Update(ctx, failed)
	}

	if err := write(32769); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "message") {
		t.Fatalf("a 32769-character message: got %v, want the status write refused as invalid for its message", err)
	}
	if got := fetch(ctx, t, mg); got.Status.Phase == "Failed" || len(got.Status.Conditions) != len(mg.Status.Conditions) {
		t.Errorf("the refused write stored phase %q and %d condition(s); want none of it stored", got.Status.Phase, len(got.Status.Conditions))
	}
	if err := write(32768); err != nil {
		t.Fatalf("a 32768-character message: %v, want the write stored", err)
	}
	if got := fetch(ctx, t, mg); got.Status.Phase != "Failed" {
		t.Errorf("the write at the limit stored phase %q, want Failed", got.Status.Phase)
	}
}

// TestADataPlaneWithoutBodyMutationFailsTheGateway is what strict validation is
// for. Written without it, a route carrying bodyMutation on an Envoy AI Gateway
// whose AIGatewayRoute has no such field is stored without the field, and the
// gateway goes on reporting every route guarded. Here the gateway renders
// against the full CRD and reports every route guarded. The CRD then loses the
// field, and the next pass must be refused, name the field and withdraw the
// claim. With the field back, the pass after that must recover.
func TestADataPlaneWithoutBodyMutationFailsTheGateway(t *testing.T) {
	ctx := context.Background()
	ref := &agentsv1alpha1.GuardrailRef{Name: "routegr", Version: 7}
	mg := newGateway(ctx, t, []agentsv1alpha1.ModelRouteSpec{
		{Name: "claude", ModelFamily: "anthropic", ModelID: "anthropic.claude-sonnet-4-6-v1:0", GuardrailRef: ref},
		{Name: "nova", ModelFamily: "amazon-nova", ModelID: "amazon.nova-pro-v1:0", GuardrailRef: ref},
	})
	if err := pass(ctx, mg); err != nil {
		t.Fatalf("first pass: %v", err)
	}
	if c := condition(fetch(ctx, t, mg), "GuardrailUnenforced"); c.Status != metav1.ConditionFalse {
		t.Fatalf("before the CRD changes, GuardrailUnenforced %s/%s, want False", c.Status, c.Reason)
	}

	restore := serveRoutesWithoutBodyMutation(ctx, t)

	err := pass(ctx, mg)
	if !apierrors.IsBadRequest(err) || !strings.Contains(err.Error(), "bodyMutation") {
		t.Fatalf("got %v, want the AIGatewayRoute write refused for its bodyMutation", err)
	}
	got := fetch(ctx, t, mg)
	if got.Status.Phase != "Failed" || got.Status.Endpoint != "" || len(got.Status.Routes) != 0 {
		t.Errorf("phase %q, endpoint %q, routes %v; want Failed with nothing published",
			got.Status.Phase, got.Status.Endpoint, got.Status.Routes)
	}
	for typ, status := range map[string]metav1.ConditionStatus{
		"RoutesReconciled":    metav1.ConditionFalse,
		"DataPlaneProgrammed": metav1.ConditionUnknown,
		"GuardrailUnenforced": metav1.ConditionUnknown,
	} {
		c := condition(got, typ)
		if c.Status != status || c.Reason != "ResourceRefused" {
			t.Errorf("%s %s/%s, want %s/ResourceRefused (%q)", typ, c.Status, c.Reason, status, c.Message)
		}
	}
	if msg := condition(got, "RoutesReconciled").Message; !strings.Contains(msg, "AIGatewayRoute") || !strings.Contains(msg, "bodyMutation") {
		t.Errorf("RoutesReconciled message %q does not name the resource and the field", msg)
	}

	// The data plane moves back to a release with the field.
	restore()
	if err := pass(ctx, mg); err != nil {
		t.Fatalf("pass after the CRD regained bodyMutation: %v", err)
	}
	got = fetch(ctx, t, mg)
	if c := condition(got, "GuardrailUnenforced"); got.Status.Phase != "Provisioning" || c.Status != metav1.ConditionFalse {
		t.Errorf("after the CRD regained the field: phase %q, GuardrailUnenforced %s/%s; want Provisioning with every route guarded",
			got.Status.Phase, c.Status, c.Reason)
	}
}

// newGateway creates a Ready Platform, the namespace its gateway renders into,
// and a ModelGateway over it with the given routes, and has the reconciler add
// its finalizer. Cleanup deletes the gateway through the reconciler, which
// removes everything it rendered.
func newGateway(ctx context.Context, t *testing.T, routes []agentsv1alpha1.ModelRouteSpec) *agentsv1alpha1.ModelGateway {
	t.Helper()
	name := strings.ToLower(strings.ReplaceAll(t.Name(), "_", "-"))
	if len(name) > 40 {
		name = name[len(name)-40:]
	}
	name = strings.Trim(name, "-")

	p := &platformv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: metav1.NamespaceDefault},
		Spec: platformv1alpha1.PlatformSpec{
			Persona:  "support",
			Tenant:   "acme",
			Budget:   platformv1alpha1.BudgetRef{Name: "budget"},
			Identity: platformv1alpha1.IdentitySpec{AllowedModelFamilies: []string{"anthropic", "amazon-nova", "amazon-titan"}},
		},
	}
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), p) })
	if err := k8sClient.Create(ctx, p); err != nil {
		t.Fatalf("create Platform: %v", err)
	}
	// envtest runs no namespace controller, so a deleted namespace never goes:
	// this one is left in place and reused by a later run.
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: controller.PlatformNamespace(p)}}
	if err := k8sClient.Create(ctx, ns); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create namespace: %v", err)
	}
	p.Status.Phase = "Ready"
	p.Status.Namespace = ns.Name
	if err := k8sClient.Status().Update(ctx, p); err != nil {
		t.Fatalf("mark Platform Ready: %v", err)
	}

	mg := &agentsv1alpha1.ModelGateway{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: metav1.NamespaceDefault},
		Spec: agentsv1alpha1.ModelGatewaySpec{
			PlatformRef: commonv1alpha1.LocalRef{Name: p.Name},
			Routes:      routes,
		},
	}
	t.Cleanup(func() { deleteGateway(t, mg) })
	if err := k8sClient.Create(ctx, mg); err != nil {
		t.Fatalf("create ModelGateway: %v", err)
	}
	// The first pass adds the finalizer and renders nothing.
	if err := pass(ctx, mg); err != nil {
		t.Fatalf("finalizer pass: %v", err)
	}
	return mg
}

// reconciler is the gateway reconciler as the manager runs it, with a cluster
// baseline guardrail for the routes that name none.
func reconciler() *controller.ModelGatewayReconciler {
	return &controller.ModelGatewayReconciler{
		Client:           k8sClient,
		Scheme:           scheme,
		Region:           "us-west-2",
		GuardrailID:      "baseline-gr",
		GuardrailVersion: "3",
	}
}

// pass runs one reconcile of mg.
func pass(ctx context.Context, mg *agentsv1alpha1.ModelGateway) error {
	_, err := reconciler().Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(mg)})
	return err
}

// deleteGateway deletes mg and reconciles until the reconciler's cleanup lets
// it go.
func deleteGateway(t *testing.T, mg *agentsv1alpha1.ModelGateway) {
	ctx := context.Background()
	if err := k8sClient.Delete(ctx, mg); err != nil {
		if !apierrors.IsNotFound(err) {
			t.Errorf("delete ModelGateway: %v", err)
		}
		return
	}
	for range 3 {
		if err := pass(ctx, mg); err != nil {
			t.Errorf("deletion pass: %v", err)
			return
		}
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(mg), &agentsv1alpha1.ModelGateway{}); apierrors.IsNotFound(err) {
			return
		}
	}
	t.Errorf("ModelGateway %s still present after its deletion passes", mg.Name)
}

func fetch(ctx context.Context, t *testing.T, mg *agentsv1alpha1.ModelGateway) *agentsv1alpha1.ModelGateway {
	t.Helper()
	got := &agentsv1alpha1.ModelGateway{}
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(mg), got); err != nil {
		t.Fatalf("get ModelGateway: %v", err)
	}
	return got
}

func condition(mg *agentsv1alpha1.ModelGateway, typ string) metav1.Condition {
	if c := meta.FindStatusCondition(mg.Status.Conditions, typ); c != nil {
		return *c
	}
	return metav1.Condition{Type: typ, Status: "absent"}
}

// storedBackendRefs reads the AIGatewayRoute back from the API server and
// returns each route's backend reference by route name.
func storedBackendRefs(ctx context.Context, t *testing.T, mg *agentsv1alpha1.ModelGateway) map[string]map[string]any {
	t.Helper()
	route := &unstructured.Unstructured{}
	route.SetAPIVersion("aigateway.envoyproxy.io/v1beta1")
	route.SetKind("AIGatewayRoute")
	platform := &platformv1alpha1.Platform{ObjectMeta: metav1.ObjectMeta{Name: mg.Spec.PlatformRef.Name}}
	// The reconciler names the route after the Platform's gateway.
	key := types.NamespacedName{Namespace: controller.PlatformNamespace(platform), Name: platform.Name + "-gateway"}
	if err := k8sClient.Get(ctx, key, route); err != nil {
		t.Fatalf("get AIGatewayRoute: %v", err)
	}
	rules, _, _ := unstructured.NestedSlice(route.Object, "spec", "rules")
	refs := make(map[string]map[string]any, len(rules))
	for _, r := range rules {
		rule, _ := r.(map[string]any)
		matches, _, _ := unstructured.NestedSlice(rule, "matches")
		backendRefs, _, _ := unstructured.NestedSlice(rule, "backendRefs")
		if len(matches) != 1 || len(backendRefs) != 1 {
			t.Fatalf("rule %v: want one match and one backend reference", rule)
		}
		headers, _, _ := unstructured.NestedSlice(matches[0].(map[string]any), "headers")
		if len(headers) != 1 {
			t.Fatalf("rule %v: want one header match", rule)
		}
		name, _, _ := unstructured.NestedString(headers[0].(map[string]any), "value")
		refs[name], _ = backendRefs[0].(map[string]any)
	}
	return refs
}

// crdGVK is the CustomResourceDefinition kind, read and written as
// unstructured so the suite needs no typed apiextensions client.
var crdGVK = schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"}

// backendRefProperties is where a CRD version's schema lists an AIGatewayRoute
// backend reference's fields.
var backendRefProperties = []string{"schema", "openAPIV3Schema", "properties", "spec", "properties", "rules", "items", "properties", "backendRefs", "items", "properties"}

// serveRoutesWithoutBodyMutation serves the AIGatewayRoute CRD without the
// backend reference's bodyMutation, as an Envoy AI Gateway that predates the
// field does. It returns a function that restores the CRD and waits for the API
// server to serve the field again; the test's cleanup calls it too, so a test
// that stops early still leaves the CRD whole.
func serveRoutesWithoutBodyMutation(ctx context.Context, t *testing.T) func() {
	t.Helper()
	crd := &unstructured.Unstructured{}
	crd.SetGroupVersionKind(crdGVK)
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: routeCRD}, crd); err != nil {
		t.Fatalf("get CRD: %v", err)
	}
	original, _, _ := unstructured.NestedFieldCopy(crd.Object, "spec")
	versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
	for _, v := range versions {
		version := v.(map[string]any)
		props, found, err := unstructured.NestedMap(version, backendRefProperties...)
		if err != nil || !found {
			t.Fatalf("version %v of %s lists no backend reference fields: %v", version["name"], routeCRD, err)
		}
		if _, ok := props["bodyMutation"]; !ok {
			t.Fatalf("version %v of %s has no bodyMutation to remove", version["name"], routeCRD)
		}
		delete(props, "bodyMutation")
		if err := unstructured.SetNestedMap(version, props, backendRefProperties...); err != nil {
			t.Fatal(err)
		}
	}
	if err := unstructured.SetNestedSlice(crd.Object, versions, "spec", "versions"); err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Update(ctx, crd); err != nil {
		t.Fatalf("update CRD: %v", err)
	}
	awaitBodyMutation(ctx, t, false)

	restored := false
	restore := func() {
		if restored {
			return
		}
		restored = true
		ctx := context.Background()
		crd := &unstructured.Unstructured{}
		crd.SetGroupVersionKind(crdGVK)
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: routeCRD}, crd); err != nil {
			t.Errorf("get CRD to restore it: %v", err)
			return
		}
		if err := unstructured.SetNestedField(crd.Object, original, "spec"); err != nil {
			t.Errorf("restore CRD spec: %v", err)
			return
		}
		if err := k8sClient.Update(ctx, crd); err != nil {
			t.Errorf("restore CRD: %v", err)
			return
		}
		awaitBodyMutation(ctx, t, true)
	}
	t.Cleanup(restore)
	return restore
}

// awaitBodyMutation waits until the API server takes, or refuses, a strict
// AIGatewayRoute carrying bodyMutation: a CRD's new schema reaches its
// handler a moment after the update returns. The probe is a dry run.
func awaitBodyMutation(ctx context.Context, t *testing.T, served bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		probe := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "aigateway.envoyproxy.io/v1beta1",
			"kind":       "AIGatewayRoute",
			"metadata":   map[string]any{"name": "bodymutation-probe", "namespace": metav1.NamespaceDefault},
			"spec": map[string]any{
				"rules": []any{map[string]any{
					"backendRefs": []any{map[string]any{
						"name":         "probe",
						"bodyMutation": map[string]any{"remove": []any{"probe"}},
					}},
				}},
			},
		}}
		err := k8sClient.Create(ctx, probe, client.DryRunAll, client.FieldValidation(metav1.FieldValidationStrict))
		switch {
		case served && err == nil, !served && apierrors.IsBadRequest(err):
			return
		case err != nil && !apierrors.IsBadRequest(err):
			t.Fatalf("probe the AIGatewayRoute schema: %v", err)
		case time.Now().After(deadline):
			t.Fatalf("the API server did not start serving the AIGatewayRoute schema with bodyMutation=%v (last: %v)", served, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
