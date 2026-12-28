/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package conformance

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	governancev1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/governance/v1alpha1"
	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
	"github.com/nanohype/eks-agent-platform/operators/internal/controller"
	"github.com/nanohype/eks-agent-platform/operators/test/awsfake"
)

// The rest of the suite reconciles as envtest's admin, whom no RBAC check
// refuses, so nothing there shows that the operator can write the sync identity
// with the rights it ships with, or that the identity is held to its grants.
// Here the operator runs as a ServiceAccount holding only the ClusterRole its
// kubebuilder markers generate (config/rbac/role.yaml), and a tenant's syncs as
// the ServiceAccount the operator writes, holding the chart's tenant-sync grants.

// decodeClusterRoles reads every ClusterRole in a YAML stream.
func decodeClusterRoles(t *testing.T, r io.Reader) []rbacv1.ClusterRole {
	t.Helper()
	dec := utilyaml.NewYAMLOrJSONDecoder(r, 4096)
	var roles []rbacv1.ClusterRole
	for {
		var role rbacv1.ClusterRole
		if err := dec.Decode(&role); err != nil {
			if errors.Is(err, io.EOF) {
				return roles
			}
			t.Fatalf("decode a ClusterRole: %v", err)
		}
		if role.Name != "" {
			roles = append(roles, role)
		}
	}
}

// tenantSyncRoles renders the operator chart's tenant-sync ClusterRoles. The
// template calls two Helm functions, both for labels, so it renders with
// text/template once they are stubbed. envtest runs no kube-controller-manager,
// so each aggregated role is given the rules aggregation would give it: those of
// every role its selectors match.
func tenantSyncRoles(t *testing.T) []rbacv1.ClusterRole {
	t.Helper()
	src, err := os.ReadFile(filepath.Join("..", "..", "..", "charts", "operator", "templates", "tenant-sync-rbac.yaml"))
	if err != nil {
		t.Fatalf("read the chart's tenant-sync template: %v", err)
	}
	tmpl, err := template.New("tenant-sync-rbac.yaml").Funcs(template.FuncMap{
		"include": func(string, any) string { return "" },
		"nindent": func(int, string) string { return "" },
	}).Parse(string(src))
	if err != nil {
		t.Fatalf("parse the chart's tenant-sync template: %v", err)
	}
	var out bytes.Buffer
	if err := tmpl.Execute(&out, nil); err != nil {
		t.Fatalf("render the chart's tenant-sync template: %v", err)
	}
	roles := decodeClusterRoles(t, &out)
	for i := range roles {
		if roles[i].AggregationRule == nil {
			continue
		}
		for _, sel := range roles[i].AggregationRule.ClusterRoleSelectors {
			selector, err := metav1.LabelSelectorAsSelector(&sel)
			if err != nil {
				t.Fatalf("%s's selector: %v", roles[i].Name, err)
			}
			for _, other := range roles {
				if other.AggregationRule == nil && selector.Matches(labels.Set(other.Labels)) {
					roles[i].Rules = append(roles[i].Rules, other.Rules...)
				}
			}
		}
	}
	return roles
}

// generatedOperatorRules is the ClusterRole controller-gen generates from the
// operator's kubebuilder markers.
func generatedOperatorRules(t *testing.T) []rbacv1.PolicyRule {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "..", "config", "rbac", "role.yaml"))
	if err != nil {
		t.Fatalf("open the generated operator role: %v", err)
	}
	defer func() { _ = f.Close() }()
	roles := decodeClusterRoles(t, f)
	if len(roles) != 1 {
		t.Fatalf("config/rbac/role.yaml holds %d ClusterRoles, want the one controller-gen writes", len(roles))
	}
	return roles[0].Rules
}

// boundServiceAccount writes a ServiceAccount in the suite's namespace, bound
// cluster-wide to a ClusterRole holding rules, and returns its user name. The API
// server authorizes from a cache that sees the role and the binding a moment
// after they are written, so it returns once the first rule is granted.
func boundServiceAccount(ctx context.Context, t *testing.T, name string, rules []rbacv1.PolicyRule) string {
	t.Helper()
	mustCreate(ctx, t, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNs}})
	mustCreate(ctx, t, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: rules})
	mustCreate(ctx, t, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: name, Namespace: testNs}},
	})
	user := "system:serviceaccount:" + testNs + ":" + name
	granted := &authorizationv1.ResourceAttributes{Verb: rules[0].Verbs[0], Group: rules[0].APIGroups[0], Resource: rules[0].Resources[0]}
	if len(rules[0].ResourceNames) > 0 {
		granted.Name = rules[0].ResourceNames[0]
	}
	if err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{User: user, ResourceAttributes: granted}}
		err := k8sClient.Create(ctx, review)
		return review.Status.Allowed, err
	}); err != nil {
		t.Fatalf("wait for the API server to grant %s %s %s: %v", user, granted.Verb, granted.Resource, err)
	}
	return user
}

// actingAs is a client whose every request the API server authorizes as user.
func actingAs(t *testing.T, user string) client.Client {
	t.Helper()
	c := rest.CopyConfig(cfg)
	c.Impersonate = rest.ImpersonationConfig{UserName: user}
	cl, err := client.New(c, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("client acting as %s: %v", user, err)
	}
	return cl
}

// authorizationPlatform writes a namespace-tier Platform and removes its tenant
// namespace when the test ends.
func authorizationPlatform(ctx context.Context, t *testing.T, suffix string) *platformv1alpha1.Platform {
	t.Helper()
	p := &platformv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, suffix), Namespace: testNs},
		Spec: platformv1alpha1.PlatformSpec{
			Persona: "eng", Tenant: "acme",
			Budget:   platformv1alpha1.BudgetRef{Name: "x"},
			Identity: platformv1alpha1.IdentitySpec{AllowedModelFamilies: []string{"anthropic"}},
		},
	}
	mustCreate(ctx, t, p)
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: controller.PlatformNamespace(p)}})
	})
	return p
}

// reconcileAs runs the Platform reconciler through c until it stops requeueing.
func reconcileAs(ctx context.Context, c client.Client, p *platformv1alpha1.Platform) error {
	r := &controller.PlatformReconciler{Client: c, Scheme: scheme, Concurrency: 1}
	for range 5 {
		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: p.Name, Namespace: p.Namespace}})
		if err != nil {
			return err
		}
		if res.RequeueAfter == 0 {
			return nil
		}
	}
	return errors.New("the reconcile did not converge in 5 attempts")
}

func TestSyncIdentity_UnderTheAPIServersAuthorization(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)
	for _, role := range tenantSyncRoles(t) {
		if err := k8sClient.Create(ctx, role.DeepCopy()); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatalf("install ClusterRole %s: %v", role.Name, err)
		}
	}
	operatorRules := generatedOperatorRules(t)

	// The operator, holding only what its markers generate, reconciles a
	// Platform: the RoleBinding it writes takes its bind on the tenant-sync role.
	p := authorizationPlatform(ctx, t, "p")
	tenantNS := controller.PlatformNamespace(p)
	operator := actingAs(t, boundServiceAccount(ctx, t, uniqueName(t, "operator"), operatorRules))
	if err := reconcileAs(ctx, operator, p); err != nil {
		t.Fatalf("the operator, holding only the role its markers generate, could not reconcile the Platform: %v", err)
	}
	var rb rbacv1.RoleBinding
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: "argocd-sync", Namespace: tenantNS}, &rb); err != nil {
		t.Fatalf("the sync RoleBinding was not written: %v", err)
	}
	if rb.RoleRef.Name != "eks-agent-platform-tenant-sync" {
		t.Errorf("the sync RoleBinding binds %+v, want ClusterRole eks-agent-platform-tenant-sync", rb.RoleRef)
	}

	t.Run("without its bind on the role, the operator is refused the binding", func(t *testing.T) {
		withoutBind := slices.DeleteFunc(slices.Clone(operatorRules), func(rule rbacv1.PolicyRule) bool {
			return slices.Contains(rule.Verbs, "bind")
		})
		if len(withoutBind) != len(operatorRules)-1 {
			t.Fatalf("the generated role carries %d rules granting bind, want the one", len(operatorRules)-len(withoutBind))
		}
		q := authorizationPlatform(ctx, t, "q")
		err := reconcileAs(ctx, actingAs(t, boundServiceAccount(ctx, t, uniqueName(t, "nobind"), withoutBind)), q)
		if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "sync RoleBinding") {
			t.Errorf("reconcile without bind: %v, want the sync RoleBinding refused as forbidden", err)
		}
	})

	t.Run("the sync identity grants nothing past its own grants", func(t *testing.T) {
		sync := actingAs(t, "system:serviceaccount:"+tenantNS+":argocd-sync")
		refused := func(what string, err error) {
			t.Helper()
			if !apierrors.IsForbidden(err) {
				t.Errorf("%s: %v, want it refused as forbidden", what, err)
			}
		}
		refused("a Role granting exec into pods", sync.Create(ctx, &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: "exec", Namespace: tenantNS},
			Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods/exec"}, Verbs: []string{"create"}}},
		}))
		refused("a RoleBinding to the vcluster Application's role", sync.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "wider", Namespace: tenantNS},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "eks-agent-platform-vcluster-sync"},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "argocd-sync", Namespace: tenantNS}},
		}))

		// Another pod in the namespace, the gateway's Envoy proxy as the
		// tenant would meet it: its image is mutable on a live pod. The
		// namespace enforces the restricted Pod Security profile.
		mustCreate(ctx, t, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "gateway", Namespace: tenantNS}})
		mustCreate(ctx, t, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "envoy", Namespace: tenantNS},
			Spec: corev1.PodSpec{
				ServiceAccountName: "gateway",
				SecurityContext: &corev1.PodSecurityContext{
					RunAsNonRoot:   ptr.To(true),
					SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
				},
				Containers: []corev1.Container{{
					Name: "envoy", Image: "envoyproxy/envoy:distroless-v1.36.2",
					SecurityContext: &corev1.SecurityContext{
						AllowPrivilegeEscalation: ptr.To(false),
						Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
					},
				}},
			},
		})
		var envoy corev1.Pod
		if err := sync.Get(ctx, types.NamespacedName{Name: "envoy", Namespace: tenantNS}, &envoy); err != nil {
			t.Fatalf("the sync identity could not read a pod in its namespace: %v", err)
		}
		read := envoy.DeepCopy()
		envoy.Spec.Containers[0].Image = "example.invalid/not-envoy:1"
		refused("replacing another pod's image", sync.Update(ctx, &envoy))
		refused("patching another pod's image", sync.Patch(ctx, &envoy, client.MergeFrom(read)))

		// No External Secrets kind, so no ExternalSecret naming the catalog's
		// ClusterSecretStore, which reads with the External Secrets
		// controller's own role. The API server answers for the rendered grants
		// without the kind's CRD installed.
		for _, resource := range []string{"externalsecrets", "secretstores", "pushsecrets"} {
			for _, verb := range []string{"get", "list", "watch", "create", "update", "patch", "delete"} {
				review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
					User: "system:serviceaccount:" + tenantNS + ":argocd-sync",
					ResourceAttributes: &authorizationv1.ResourceAttributes{
						Namespace: tenantNS, Verb: verb, Group: "external-secrets.io", Resource: resource,
					},
				}}
				if err := k8sClient.Create(ctx, review); err != nil {
					t.Fatalf("review %s %s: %v", verb, resource, err)
				}
				if review.Status.Allowed {
					t.Errorf("the sync identity may %s external-secrets.io %s, want it refused", verb, resource)
				}
			}
		}

		if err := sync.Create(ctx, &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: "reader", Namespace: tenantNS},
			Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get"}}},
		}); err != nil {
			t.Errorf("a Role within the tenant-sync grants was refused: %v", err)
		}
	})

	t.Run("the operator reads, replaces and deletes no RoleBinding but its own", func(t *testing.T) {
		other := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "tenant-reader", Namespace: tenantNS},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "view"},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "default", Namespace: tenantNS}},
		}
		mustCreate(ctx, t, other)
		key := client.ObjectKeyFromObject(other)
		var seen rbacv1.RoleBinding
		if err := operator.Get(ctx, key, &seen); !apierrors.IsForbidden(err) {
			t.Errorf("the operator reading RoleBinding %s: %v, want it refused as forbidden", key, err)
		}
		widened := other.DeepCopy()
		widened.Subjects = append(widened.Subjects, rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "system:authenticated"})
		if err := operator.Update(ctx, widened); !apierrors.IsForbidden(err) {
			t.Errorf("the operator replacing RoleBinding %s: %v, want it refused as forbidden", key, err)
		}
		if err := operator.Delete(ctx, other); !apierrors.IsForbidden(err) {
			t.Errorf("the operator deleting RoleBinding %s: %v, want it refused as forbidden", key, err)
		}
	})

	t.Run("a binding a sync widens is put back on the operator's next pass", func(t *testing.T) {
		// RBAC grants RoleBindings whole, so the tenant's own syncs can add a
		// subject outside the namespace to the operator's binding; refusing that
		// is admission's. The operator's next pass takes it back out.
		sync := actingAs(t, "system:serviceaccount:"+tenantNS+":argocd-sync")
		var live rbacv1.RoleBinding
		key := types.NamespacedName{Name: "argocd-sync", Namespace: tenantNS}
		if err := sync.Get(ctx, key, &live); err != nil {
			t.Fatalf("the sync identity could not read its binding: %v", err)
		}
		want := slices.Clone(live.Subjects)
		live.Subjects = append(live.Subjects,
			rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "system:authenticated"},
			rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "default", Namespace: testNs})
		if err := sync.Update(ctx, &live); err != nil {
			t.Fatalf("the sync identity widening its own binding: %v; this test shows the operator puts it back, so it needs the write to land", err)
		}
		if err := reconcileAs(ctx, operator, p); err != nil {
			t.Fatalf("the operator's next pass: %v", err)
		}
		if err := k8sClient.Get(ctx, key, &live); err != nil {
			t.Fatalf("read the binding back: %v", err)
		}
		if !slices.Equal(live.Subjects, want) {
			t.Errorf("after the operator's pass the binding's subjects are %+v, want %+v", live.Subjects, want)
		}
	})

	t.Run("a policy a sync deletes or widens is put back on the operator's next pass", func(t *testing.T) {
		sync := actingAs(t, "system:serviceaccount:"+tenantNS+":argocd-sync")
		var egress, ingress networkingv1.NetworkPolicy
		egressKey := types.NamespacedName{Name: "tenant-egress", Namespace: tenantNS}
		ingressKey := types.NamespacedName{Name: "tenant-ingress", Namespace: tenantNS}
		if err := k8sClient.Get(ctx, egressKey, &egress); err != nil {
			t.Fatalf("read tenant-egress: %v", err)
		}
		if err := k8sClient.Get(ctx, ingressKey, &ingress); err != nil {
			t.Fatalf("read tenant-ingress: %v", err)
		}
		wantEgress, wantIngress := egress.Spec, ingress.Spec
		if err := sync.Delete(ctx, &ingress); err != nil {
			t.Fatalf("the sync identity deleting tenant-ingress: %v; this test shows the operator puts it back, so it needs the delete to land", err)
		}
		widened := egress.DeepCopy()
		widened.Spec.Egress = append(widened.Spec.Egress, networkingv1.NetworkPolicyEgressRule{})
		if err := sync.Patch(ctx, widened, client.MergeFrom(&egress)); err != nil {
			t.Fatalf("the sync identity widening tenant-egress: %v; this test shows the operator puts it back, so it needs the patch to land", err)
		}
		if err := reconcileAs(ctx, operator, p); err != nil {
			t.Fatalf("the operator's next pass: %v", err)
		}
		if err := k8sClient.Get(ctx, ingressKey, &ingress); err != nil {
			t.Errorf("tenant-ingress after the operator's pass: %v, want it written again", err)
		} else if !reflect.DeepEqual(ingress.Spec, wantIngress) {
			t.Errorf("tenant-ingress after the operator's pass is %+v, want %+v", ingress.Spec, wantIngress)
		}
		if err := k8sClient.Get(ctx, egressKey, &egress); err != nil {
			t.Fatalf("read tenant-egress back: %v", err)
		}
		if !reflect.DeepEqual(egress.Spec, wantEgress) {
			t.Errorf("tenant-egress after the operator's pass carries %d egress rules, want the operator's %d", len(egress.Spec.Egress), len(wantEgress.Egress))
		}
	})

	t.Run("a binding rebound elsewhere and held by a finalizer is replaced with the operator's scoped verbs", func(t *testing.T) {
		// The replace path reads, clears, deletes and writes the binding, and
		// the operator holds the first three on argocd-sync alone.
		key := types.NamespacedName{Name: "argocd-sync", Namespace: tenantNS}
		var live rbacv1.RoleBinding
		if err := k8sClient.Get(ctx, key, &live); err != nil {
			t.Fatalf("read the binding: %v", err)
		}
		if err := k8sClient.Delete(ctx, &live); err != nil {
			t.Fatalf("delete the binding: %v", err)
		}
		mustCreate(ctx, t, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "argocd-sync", Namespace: tenantNS, Finalizers: []string{"tenant.example/hold"}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "view"},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "default", Namespace: tenantNS}},
		})
		if err := reconcileAs(ctx, operator, p); err != nil {
			t.Fatalf("the operator's pass over the rebound binding: %v", err)
		}
		if err := k8sClient.Get(ctx, key, &live); err != nil {
			t.Fatalf("read the binding back: %v", err)
		}
		want := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "eks-agent-platform-tenant-sync"}
		if live.RoleRef != want || len(live.Finalizers) != 0 || live.DeletionTimestamp != nil {
			t.Errorf("after the operator's pass the binding binds %+v with finalizers %v (deleting %v), want %+v and a live binding",
				live.RoleRef, live.Finalizers, live.DeletionTimestamp, want)
		}
	})

	t.Run("the vcluster Application's identity installs and prunes the chart's kinds, the host Role among them, which the tenant's cannot", func(t *testing.T) {
		// Bound here as the operator binds it on the vcluster tier, in a
		// namespace whose tenant identity is refused the same Role above.
		mustCreate(ctx, t, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "argocd-vcluster-sync", Namespace: tenantNS}})
		mustCreate(ctx, t, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "argocd-vcluster-sync", Namespace: tenantNS},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "eks-agent-platform-vcluster-sync"},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "argocd-vcluster-sync", Namespace: tenantNS}},
		})
		vclusterSync := actingAs(t, "system:serviceaccount:"+tenantNS+":argocd-vcluster-sync")
		if err := vclusterSync.Create(ctx, &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: "vc-vcluster", Namespace: tenantNS},
			Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{""}, Resources: []string{"pods", "pods/attach", "pods/portforward", "pods/exec"},
				Verbs: []string{"create", "delete", "patch", "update", "get", "list", "watch"},
			}},
		}); err != nil {
			t.Errorf("the vcluster Application's identity was refused the chart's host Role: %v", err)
		}

		// One object of each other kind the chart renders, taken through the
		// requests a sync sends: kubectl's apply reads it, creates it, and
		// patches it, after the server-side diff's dry-run patch; auth reconcile
		// updates a Role or RoleBinding; a prune deletes it. Nothing lists or
		// watches: Argo CD diffs against its own cache.
		labels := map[string]string{"app": "vcluster"}
		objects := []client.Object{
			&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "vc-chart-sa", Namespace: tenantNS}},
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "vc-chart-secret", Namespace: tenantNS}},
			&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "vc-chart-svc", Namespace: tenantNS},
				Spec:       corev1.ServiceSpec{Selector: labels, Ports: []corev1.ServicePort{{Port: 443}}},
			},
			&rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "vc-chart-binding", Namespace: tenantNS},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "vc-vcluster"},
				Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "vc-chart-sa", Namespace: tenantNS}},
			},
			&appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: "vc-chart-sts", Namespace: tenantNS},
				Spec: appsv1.StatefulSetSpec{
					Selector: &metav1.LabelSelector{MatchLabels: labels},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: labels},
						Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "syncer", Image: "ghcr.io/loft-sh/vcluster:0.36.1"}}},
					},
				},
			},
		}
		applied := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"app.kubernetes.io/instance":"vcluster"}}}`))
		for _, obj := range objects {
			read := obj.DeepCopyObject().(client.Object)
			if err := vclusterSync.Get(ctx, client.ObjectKeyFromObject(obj), read); !apierrors.IsNotFound(err) {
				t.Errorf("reading %T %s before it exists: %v, want NotFound, not a refusal", obj, obj.GetName(), err)
			}
			if err := vclusterSync.Create(ctx, obj); err != nil {
				t.Errorf("the vcluster Application's identity was refused creating %T %s: %v", obj, obj.GetName(), err)
				continue
			}
			if err := vclusterSync.Patch(ctx, obj.DeepCopyObject().(client.Object), applied, client.DryRunAll); err != nil {
				t.Errorf("the vcluster Application's identity was refused the dry-run patch of %T %s: %v", obj, obj.GetName(), err)
			}
			if err := vclusterSync.Patch(ctx, obj, applied); err != nil {
				t.Errorf("the vcluster Application's identity was refused patching %T %s: %v", obj, obj.GetName(), err)
			}
			if err := vclusterSync.Update(ctx, obj); err != nil {
				t.Errorf("the vcluster Application's identity was refused updating %T %s: %v", obj, obj.GetName(), err)
			}
		}
		for i := len(objects) - 1; i >= 0; i-- {
			if err := vclusterSync.Delete(ctx, objects[i]); err != nil {
				t.Errorf("the vcluster Application's identity was refused pruning %T %s: %v", objects[i], objects[i].GetName(), err)
			}
		}
	})
}

// vclusterAuthorizationPlatform writes a vcluster-tier Platform, with its tenant
// namespace and what the suite's fake vcluster needs: the published kubeconfig
// and the synced tenant ServiceAccount.
func vclusterAuthorizationPlatform(ctx context.Context, t *testing.T, suffix string) *platformv1alpha1.Platform {
	t.Helper()
	p := &platformv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, suffix), Namespace: testNs},
		Spec: platformv1alpha1.PlatformSpec{
			Persona: "eng", Tenant: "acme",
			Budget:    platformv1alpha1.BudgetRef{Name: "x"},
			Identity:  platformv1alpha1.IdentitySpec{AllowedModelFamilies: []string{"anthropic"}},
			Isolation: isolationVCluster,
		},
	}
	mustCreate(ctx, t, p)
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: controller.PlatformNamespace(p)}})
	})
	if err := k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: controller.PlatformNamespace(p)}}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("pre-create the tenant namespace: %v", err)
	}
	seedVClusterKubeconfig(ctx, t, p)
	seedSyncedSA(ctx, t, p)
	return p
}

// everyClusterScopedKind is a project's list that admits all of them.
var everyClusterScopedKind = []interface{}{map[string]interface{}{"group": "*", "kind": "*"}}

// argoCDImpersonation has argocd-cm set Argo CD's sync impersonation switch to
// value, and removes it when the test ends.
func argoCDImpersonation(ctx context.Context, t *testing.T, value string) {
	t.Helper()
	settings := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "argocd-cm", Namespace: "argocd"}}
	if err := k8sClient.Delete(ctx, settings); client.IgnoreNotFound(err) != nil {
		t.Fatalf("replace argocd-cm: %v", err)
	}
	settings.Data = map[string]string{"application.sync.impersonation.enabled": value}
	mustCreate(ctx, t, settings)
}

// checkProjectAdmits holds the project the operator wrote for p to admit the
// cluster-scoped kinds want, and returns it.
func checkProjectAdmits(ctx context.Context, t *testing.T, when string, p *platformv1alpha1.Platform, want []interface{}) *unstructured.Unstructured {
	t.Helper()
	project := &unstructured.Unstructured{}
	project.SetGroupVersionKind(schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "AppProject"})
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: p.Name, Namespace: "argocd"}, project); err != nil {
		t.Fatalf("%s: get the Platform's project: %v", when, err)
	}
	got, _, err := unstructured.NestedSlice(project.Object, "spec", "clusterResourceWhitelist")
	if err != nil || len(got) != len(want) || (len(want) > 0 && !reflect.DeepEqual(got, want)) {
		t.Errorf("%s: the project admits cluster-scoped kinds %v (%v), want %v", when, got, err, want)
	}
	return project
}

// checkClusterScopedKinds is checkProjectAdmits, and holds p's stored
// ClusterScopedKindsAdmitted condition to say so, for reason, in a message naming
// mentions.
func checkClusterScopedKinds(ctx context.Context, t *testing.T, when string, p *platformv1alpha1.Platform, want []interface{}, reason, mentions string) {
	t.Helper()
	project := checkProjectAdmits(ctx, t, when, p, want)
	accounts, _, _ := unstructured.NestedSlice(project.Object, "spec", "destinationServiceAccounts")
	if len(accounts) == 0 || !reflect.DeepEqual(accounts[len(accounts)-1], map[string]interface{}{
		"server": "*", "namespace": "*", "defaultServiceAccount": controller.PlatformNamespace(p) + ":argocd-no-access",
	}) {
		t.Errorf("%s: the project's destinationServiceAccounts are %v, want the last to name argocd-no-access for every other cluster", when, accounts)
	}
	var stored platformv1alpha1.Platform
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: p.Name, Namespace: p.Namespace}, &stored); err != nil {
		t.Fatalf("%s: get the Platform: %v", when, err)
	}
	cond := apimeta.FindStatusCondition(stored.Status.Conditions, "ClusterScopedKindsAdmitted")
	if cond == nil || cond.Reason != reason || (cond.Status == metav1.ConditionTrue) != (len(want) > 0) || !strings.Contains(cond.Message, mentions) {
		t.Errorf("%s: the Platform's ClusterScopedKindsAdmitted condition is %+v, want reason %s naming %q", when, cond, reason, mentions)
	}
}

// TestVClusterTierProject_AdmitsClusterScopedKindsWhileArgoCDImpersonates: the
// operator, holding only the role its markers generate, reads Argo CD's sync
// impersonation switch and the Applications in the Platform's project, and has the
// project admit every cluster-scoped kind only while the switch is on, every one
// of those Applications names the Platform's vcluster, and the Platform is not
// being deleted. A teardown pass closes the list though something the vcluster
// synced to the host holds the teardown. Each pass here is a whole reconcile, so
// the project is what the installed AppProject schema keeps, and the reason is
// what the Platform's stored status carries.
func TestVClusterTierProject_AdmitsClusterScopedKindsWhileArgoCDImpersonates(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)
	for _, role := range tenantSyncRoles(t) {
		if err := k8sClient.Create(ctx, role.DeepCopy()); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatalf("install ClusterRole %s: %v", role.Name, err)
		}
	}
	p := vclusterAuthorizationPlatform(ctx, t, "vckinds")
	r := newVClusterPlatformReconciler(newFakeVCluster())
	r.Client = actingAs(t, boundServiceAccount(ctx, t, uniqueName(t, "vckindsop"), generatedOperatorRules(t)))
	pass := func(when string, want []interface{}, reason, mentions string) {
		t.Helper()
		reconcileVCluster(ctx, t, r, p)
		checkClusterScopedKinds(ctx, t, when, p, want, reason, mentions)
	}

	pass("with no argocd-cm", nil, "SyncImpersonationOff", "application.sync.impersonation.enabled")
	argoCDImpersonation(ctx, t, "true")
	pass("with impersonation on", everyClusterScopedKind, "Admitted", "")

	stray := &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{
		"project":     p.Name,
		"source":      map[string]interface{}{"repoURL": "https://github.com/nanohype/example"},
		"destination": map[string]interface{}{"server": "https://kubernetes.default.svc", "namespace": controller.PlatformNamespace(p)},
	}}}
	stray.SetGroupVersionKind(schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "Application"})
	stray.SetNamespace("argocd")
	stray.SetName(uniqueName(t, "stray"))
	mustCreate(ctx, t, stray)
	pass("with an Application naming the host", nil, "ApplicationElsewhere", stray.GetName())
	if err := k8sClient.Delete(ctx, stray); err != nil {
		t.Fatalf("delete the stray Application: %v", err)
	}
	pass("once that Application is gone", everyClusterScopedKind, "Admitted", "")

	argoCDImpersonation(ctx, t, "false")
	pass("with impersonation off again", nil, "SyncImpersonationOff", "application.sync.impersonation.enabled")
	argoCDImpersonation(ctx, t, "true")
	pass("with impersonation on again", everyClusterScopedKind, "Admitted", "")

	if err := k8sClient.Delete(ctx, p); err != nil {
		t.Fatalf("delete the Platform: %v", err)
	}
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: p.Name, Namespace: p.Namespace}})
	if err != nil || res.RequeueAfter == 0 {
		t.Fatalf("the first teardown pass: %+v, %v, want it held by the synced ServiceAccount still on the host", res, err)
	}
	checkClusterScopedKinds(ctx, t, "once the Platform is being deleted", p, nil, "PlatformDeleted", "being deleted")
}

// TestVClusterTierProject_SaysWhatItAdmitsWhenALaterStepFails: the operator writes
// the project before it reaches AWS, so the Platform's stored condition says what
// the project admits though every pass then fails in the IAM step, whichever way
// the switch last went.
func TestVClusterTierProject_SaysWhatItAdmitsWhenALaterStepFails(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)
	p := vclusterAuthorizationPlatform(ctx, t, "vcsays")
	throttled := errors.New("throttled")
	iamFake := awsfake.NewIAM()
	iamFake.GetReturnsErr = throttled
	r := newVClusterPlatformReconciler(newFakeVCluster())
	r.IAM, r.IAMCfg = iamFake, newScopingReconciler(iamFake).IAMCfg
	pass := func(when string, want []interface{}, reason string) {
		t.Helper()
		var err error
		for range 6 {
			if _, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: p.Name, Namespace: p.Namespace}}); err != nil {
				break
			}
		}
		if !errors.Is(err, throttled) {
			t.Fatalf("%s: the pass returned %v, want it failed by the IAM step", when, err)
		}
		checkClusterScopedKinds(ctx, t, when, p, want, reason, "")
	}

	argoCDImpersonation(ctx, t, "true")
	pass("with impersonation on, on a Platform no pass has ever completed", everyClusterScopedKind, "Admitted")
	argoCDImpersonation(ctx, t, "false")
	pass("with impersonation off", nil, "SyncImpersonationOff")
	argoCDImpersonation(ctx, t, "true")
	pass("with impersonation on again", everyClusterScopedKind, "Admitted")
}

// TestVClusterTierProject_ClosesHoweverAPassEnds: once impersonation goes off, the
// first pass over the Platform empties the project's list and stores why, wherever
// that pass then stops: at its first step, on a team name that makes no label
// value, which the project carries as well; at the rest of the project, on
// SLOPolicies that do not read; or inside the vcluster, which the tenant
// administers. It does so for a Platform the kill switch holds as for one that is
// Ready. A settled Platform's next pass comes about a minute after the last, which
// is what bounds the time an open list outlives the switch.
func TestVClusterTierProject_ClosesHoweverAPassEnds(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)
	unread := errors.New("the SLOPolicies do not read")
	refused := errors.New("refused inside the vcluster")
	for _, tc := range []struct {
		name, suffix string
		// meets changes what the Platform's next pass meets.
		meets func(r *controller.PlatformReconciler, p *platformv1alpha1.Platform)
		// stops reports whether err is the one that pass ends with.
		stops func(err error) bool
	}{
		{"a pass that fails nowhere", "vcsettled", func(*controller.PlatformReconciler, *platformv1alpha1.Platform) {},
			func(err error) bool { return err == nil }},
		{"a first step that fails", "vcteam", func(_ *controller.PlatformReconciler, p *platformv1alpha1.Platform) {
			edited := getPlatform(ctx, t, p.Namespace, p.Name)
			edited.Spec.Tenant = "growth team"
			if err := k8sClient.Update(ctx, edited); err != nil {
				t.Fatalf("rename the Platform's team: %v", err)
			}
		}, func(err error) bool { return apierrors.IsInvalid(err) && strings.Contains(err.Error(), "growth team") }},
		{"a project that cannot be rendered", "vcslo", func(r *controller.PlatformReconciler, _ *platformv1alpha1.Platform) {
			host, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
			if err != nil {
				t.Fatalf("a client of the host: %v", err)
			}
			r.Client = interceptor.NewClient(host, interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*governancev1alpha1.SLOPolicyList); ok {
						return unread
					}
					return c.List(ctx, list, opts...)
				},
			})
		}, func(err error) bool { return errors.Is(err, unread) }},
		{"a vcluster that refuses the operator", "vcrefuses", func(r *controller.PlatformReconciler, _ *platformv1alpha1.Platform) {
			r.VCluster = &fakeVClusterFactory{vc: fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return refused
				},
			}).Build()}
		}, func(err error) bool { return errors.Is(err, refused) }},
	} {
		for _, phase := range []string{phaseReady, phaseSuspended} {
			when, suffix := phase+", "+tc.name, tc.suffix+strings.ToLower(phase[:1])
			argoCDImpersonation(ctx, t, "true")
			p := vclusterAuthorizationPlatform(ctx, t, suffix)
			iamFake := awsfake.NewIAM()
			r := newVClusterPlatformReconciler(newFakeVCluster())
			r.IAM, r.IAMCfg = iamFake, newScopingReconciler(iamFake).IAMCfg
			reconcileIAM(ctx, t, r, p)
			if phase == phaseSuspended {
				if _, err := iamFake.TagRole(ctx, &iam.TagRoleInput{
					RoleName: aws.String(path.Base(getPlatform(ctx, t, p.Namespace, p.Name).Status.IamRoleArn)),
					Tags:     []iamtypes.Tag{{Key: aws.String("platform.nanohype.dev/suspended"), Value: aws.String("true")}},
				}); err != nil {
					t.Fatalf("suspend the Platform: %v", err)
				}
				reconcileIAM(ctx, t, r, p)
			}
			if got := getPlatform(ctx, t, p.Namespace, p.Name).Status.Phase; got != phase {
				t.Fatalf("%s: the Platform is %s before the switch goes off", when, got)
			}
			checkClusterScopedKinds(ctx, t, when+", before", p, everyClusterScopedKind, "Admitted", "")

			tc.meets(r, p)
			argoCDImpersonation(ctx, t, "false")
			if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: p.Name, Namespace: p.Namespace}}); !tc.stops(err) {
				t.Errorf("%s: the pass returned %v, which is not how this case ends one", when, err)
			}
			checkClusterScopedKinds(ctx, t, when, p, nil, "SyncImpersonationOff", "application.sync.impersonation.enabled")
		}
	}
}

// TestVClusterTierProject_ARefusedStatusHoldsUpNothingElse: what the project admits
// goes on the Platform's status before a pass reaches the tenant's AWS access. An API
// server that refuses the status holds up neither the list nor what the pass takes
// off the tenant role. The pass returns the refusal, and one after the API server
// takes the status again stores what the project admits.
func TestVClusterTierProject_ARefusedStatusHoldsUpNothingElse(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)
	argoCDImpersonation(ctx, t, "true")
	p := vclusterAuthorizationPlatform(ctx, t, "vcstatus")
	iamFake := awsfake.NewIAM()
	r := newVClusterPlatformReconciler(newFakeVCluster())
	r.IAM, r.IAMCfg = iamFake, newScopingReconciler(iamFake).IAMCfg
	reconcileIAM(ctx, t, r, p)
	checkClusterScopedKinds(ctx, t, "before", p, everyClusterScopedKind, "Admitted", "")
	role := path.Base(getPlatform(ctx, t, p.Namespace, p.Name).Status.IamRoleArn)
	mayInvoke := func() bool {
		doc, _ := iamFake.InlinePolicy(role, scopingPolicyName)
		return strings.Contains(doc, "anthropic")
	}
	if !mayInvoke() {
		t.Fatal("the tenant role's model scope does not name the family the Platform declares")
	}

	edit(ctx, t, p, func(p *platformv1alpha1.Platform) { p.Spec.Identity.AllowedModelFamilies = nil })
	argoCDImpersonation(ctx, t, "false")
	r.Client = refusingClient(t, refuse[*platformv1alpha1.Platform]("status"))
	if err := pass(ctx, r, p); !errors.Is(err, errRefused) {
		t.Errorf("the pass returned %v, want the refusal", err)
	}
	checkProjectAdmits(ctx, t, "with the status refused", p, nil)
	if mayInvoke() {
		t.Error("with the status refused, the tenant role's model scope still names the family the edit dropped")
	}

	r.Client = k8sClient
	reconcileIAM(ctx, t, r, p)
	checkClusterScopedKinds(ctx, t, "with the status taken again", p, nil, "SyncImpersonationOff", "application.sync.impersonation.enabled")
}

// TestVClusterTierProject_ARefusedListHidesNoRefusedGrant: a pass that is refused both
// of the writes it makes ahead of its steps, the one that takes back the grant to
// impersonate people and the one that empties the project's list, returns the grant's
// refusal and does not report the edit as observed. With attribution removed, no later
// step writes the grant, so nothing else says that it stands. The project's own step
// empties the list.
func TestVClusterTierProject_ARefusedListHidesNoRefusedGrant(t *testing.T) {
	ctx := context.Background()
	argoCDImpersonation(ctx, t, "true")
	r, p := attributedOn(ctx, t, isolationVCluster, awsfake.NewIAM(), attributedOperator)
	checkClusterScopedKinds(ctx, t, "before", p, everyClusterScopedKind, "Admitted", "")

	declareOperators(ctx, t, p)
	argoCDImpersonation(ctx, t, "false")
	patches := 0
	r.Client = refusingClient(t, func(verb string, obj runtime.Object) bool {
		if verb == "patch" && obj.GetObjectKind().GroupVersionKind().Kind == "AppProject" {
			patches++
			return true
		}
		return refuseGrantWrites(verb, obj)
	})
	if err := pass(ctx, r, p); !errors.Is(err, errRefused) {
		t.Errorf("the pass returned %v, want the grant's refusal", err)
	}
	if patches != 1 {
		t.Errorf("the pass tried to empty the list by itself %d times, want once", patches)
	}
	if got := getPlatform(ctx, t, p.Namespace, p.Name); got.Status.ObservedGeneration == got.Generation {
		t.Error("the status reports the edit as observed while the grant stands")
	}
	checkClusterScopedKinds(ctx, t, "with both refused", p, nil, "SyncImpersonationOff", "application.sync.impersonation.enabled")
}

// rulesWithout is rules less verb on resource, whatever else they grant with it.
func rulesWithout(rules []rbacv1.PolicyRule, resource, verb string) []rbacv1.PolicyRule {
	var out []rbacv1.PolicyRule
	for _, rule := range rules {
		others := *rule.DeepCopy()
		others.Resources = slices.DeleteFunc(others.Resources, func(r string) bool { return r == resource })
		if len(others.Resources) > 0 {
			out = append(out, others)
		}
		if len(others.Resources) == len(rule.Resources) {
			continue
		}
		left := *rule.DeepCopy()
		left.Resources = []string{resource}
		left.Verbs = slices.DeleteFunc(left.Verbs, func(v string) bool { return v == verb })
		if len(left.Verbs) > 0 {
			out = append(out, left)
		}
	}
	return out
}

// TestVClusterTierProject_ClosesWhenTheOperatorMayNotRead: an operator whose role
// lacks a read that decides the project's list, of Argo CD's settings or of its
// Applications, cannot tell whether an open one is still backed. Its next pass
// empties the list, has the condition name the read, and goes on to the rest of the
// Platform. Once the role holds the read, a pass opens the list again.
func TestVClusterTierProject_ClosesWhenTheOperatorMayNotRead(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)
	for _, role := range tenantSyncRoles(t) {
		if err := k8sClient.Create(ctx, role.DeepCopy()); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatalf("install ClusterRole %s: %v", role.Name, err)
		}
	}
	argoCDImpersonation(ctx, t, "true")
	p := vclusterAuthorizationPlatform(ctx, t, "vcunread")
	r := newVClusterPlatformReconciler(newFakeVCluster())
	whole := actingAs(t, boundServiceAccount(ctx, t, uniqueName(t, "vcwholeop"), generatedOperatorRules(t)))
	for _, denied := range []struct{ resource, verb, suffix string }{{"configmaps", "get", "vcnocm"}, {"applications", "list", "vcnoapp"}} {
		r.Client = whole
		reconcileVCluster(ctx, t, r, p)
		checkClusterScopedKinds(ctx, t, "with every read", p, everyClusterScopedKind, "Admitted", "")

		r.Client = actingAs(t, boundServiceAccount(ctx, t, uniqueName(t, denied.suffix),
			rulesWithout(generatedOperatorRules(t), denied.resource, denied.verb)))
		reconcileVCluster(ctx, t, r, p)
		checkClusterScopedKinds(ctx, t, "refused "+denied.verb+" on "+denied.resource, p, nil, "ReadForbidden", denied.resource)
		if phase := getPlatform(ctx, t, p.Namespace, p.Name).Status.Phase; phase != phaseReady {
			t.Errorf("refused %s on %s: the Platform is %s, want the pass to go on to %s", denied.verb, denied.resource, phase, phaseReady)
		}
	}
	r.Client = whole
	reconcileVCluster(ctx, t, r, p)
	checkClusterScopedKinds(ctx, t, "with every read again", p, everyClusterScopedKind, "Admitted", "")
}

// TestSyncIdentity_VClusterTierUnderTheAPIServersAuthorization: on the vcluster
// tier, the operator, holding only the role its markers generate, binds the
// vcluster Application's sync identity to eks-agent-platform-vcluster-sync by
// its bind on that name, and writes the project that names it. It binds no
// tenant identity on the host, whose Applications sync into the vcluster alone.
// Without that bind, Kubernetes refuses the binding, since the operator does
// not hold the role's grants.
func TestSyncIdentity_VClusterTierUnderTheAPIServersAuthorization(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)
	for _, role := range tenantSyncRoles(t) {
		if err := k8sClient.Create(ctx, role.DeepCopy()); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatalf("install ClusterRole %s: %v", role.Name, err)
		}
	}
	operatorRules := generatedOperatorRules(t)
	reconciler := func(c client.Client) *controller.PlatformReconciler {
		r := newVClusterPlatformReconciler(newFakeVCluster())
		r.Client = c
		return r
	}

	p := vclusterAuthorizationPlatform(ctx, t, "vcp")
	tenantNS := controller.PlatformNamespace(p)
	operator := actingAs(t, boundServiceAccount(ctx, t, uniqueName(t, "vcoperator"), operatorRules))
	reconcileVCluster(ctx, t, reconciler(operator), p)

	var rb rbacv1.RoleBinding
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: "argocd-vcluster-sync", Namespace: tenantNS}, &rb); err != nil {
		t.Fatalf("the operator did not write the argocd-vcluster-sync RoleBinding: %v", err)
	}
	want := []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "argocd-vcluster-sync", Namespace: tenantNS}}
	if rb.RoleRef.Name != "eks-agent-platform-vcluster-sync" || !slices.Equal(rb.Subjects, want) {
		t.Errorf("the argocd-vcluster-sync RoleBinding binds %+v to %+v, want ClusterRole eks-agent-platform-vcluster-sync to %+v", rb.Subjects, rb.RoleRef, want)
	}
	// The tenant's Applications sync into the vcluster alone, so the host holds
	// no binding of theirs.
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: "argocd-sync", Namespace: tenantNS}, &rbacv1.RoleBinding{}); !apierrors.IsNotFound(err) {
		t.Errorf("the argocd-sync RoleBinding on the vcluster tier's host namespace: %v, want none", err)
	}
	projects := &unstructured.UnstructuredList{}
	projects.SetGroupVersionKind(schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "AppProjectList"})
	if err := k8sClient.List(ctx, projects, client.InNamespace("argocd"), client.MatchingLabels{"agents.nanohype.dev/platform": p.Name}); err != nil {
		t.Fatalf("list the Platform's projects: %v", err)
	}
	named := 0
	for _, ap := range projects.Items {
		accounts, _, _ := unstructured.NestedSlice(ap.Object, "spec", "destinationServiceAccounts")
		for _, raw := range accounts {
			if a, _ := raw.(map[string]interface{}); a["defaultServiceAccount"] == "argocd-vcluster-sync" {
				named++
			}
		}
	}
	if len(projects.Items) != 2 || named != 1 {
		t.Errorf("the operator wrote %d projects for the Platform, %d of them naming argocd-vcluster-sync; want its own and the vcluster Application's, one naming it", len(projects.Items), named)
	}

	t.Run("without its bind on the vcluster role, the operator is refused that binding", func(t *testing.T) {
		withoutVClusterBind := slices.Clone(operatorRules)
		for i, rule := range withoutVClusterBind {
			if slices.Contains(rule.Verbs, "bind") {
				rule = *rule.DeepCopy()
				rule.ResourceNames = slices.DeleteFunc(rule.ResourceNames, func(n string) bool { return n == "eks-agent-platform-vcluster-sync" })
				withoutVClusterBind[i] = rule
			}
		}
		q := vclusterAuthorizationPlatform(ctx, t, "vcq")
		r := reconciler(actingAs(t, boundServiceAccount(ctx, t, uniqueName(t, "vcnobind"), withoutVClusterBind)))
		var err error
		for range 6 {
			var res ctrl.Result
			if res, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: q.Name, Namespace: q.Namespace}}); err != nil || res.RequeueAfter == 0 {
				break
			}
		}
		if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "vcluster sync RoleBinding") {
			t.Errorf("reconcile without bind on the vcluster role: %v, want the vcluster sync RoleBinding refused as forbidden", err)
		}
	})
}
