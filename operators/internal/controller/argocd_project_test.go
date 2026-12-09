/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
)

// heldProject is an AppProject someone already holds under name, labelled as
// labels says, with a spec the test can tell apart from the operator's.
func heldProject(name string, labels map[string]string) *unstructured.Unstructured {
	ap := &unstructured.Unstructured{}
	ap.SetGroupVersionKind(appProjectGVK)
	ap.SetName(name)
	ap.SetNamespace(argoCDNamespace)
	ap.SetLabels(labels)
	_ = unstructured.SetNestedField(ap.Object, "held by another writer", "spec", "description")
	return ap
}

func readProject(ctx context.Context, t *testing.T, c client.Client, name string) *unstructured.Unstructured {
	t.Helper()
	ap := &unstructured.Unstructured{}
	ap.SetGroupVersionKind(appProjectGVK)
	if err := c.Get(ctx, client.ObjectKey{Namespace: argoCDNamespace, Name: name}, ap); err != nil {
		t.Fatalf("read AppProject %s: %v", name, err)
	}
	return ap
}

// TestAppProjectWritersTakeOverNoProjectOfAnother: neither project the operator
// writes for a Platform overwrites an AppProject of the same name that it did
// not write for that Platform: one with no Platform label, as Argo CD's default
// project and landing-zone's platform project are, or one labelled for another
// Platform. Each refusal names the project in its error and in a Warning event
// on the Platform, the project is left as it was, and no identity is written
// for a vcluster project the Platform does not hold.
func TestAppProjectWritersTakeOverNoProjectOfAnother(t *testing.T) {
	ctx := context.Background()
	p := syncIdentityPlatform(isolationVCluster)
	writers := []struct {
		name    string
		project string
		write   func(*PlatformReconciler) error
	}{
		{"the Platform's project", p.Name, func(r *PlatformReconciler) error { return r.ensureAppProject(ctx, p) }},
		{"the vcluster Application's project", vclusterProjectName(p), func(r *PlatformReconciler) error {
			return r.ensureVClusterSyncProject(ctx, p, testVClusterCfg)
		}},
	}
	for _, w := range writers {
		for _, holder := range []struct {
			name   string
			labels map[string]string
		}{
			{"no Platform label", map[string]string{"app.kubernetes.io/managed-by": "landing-zone"}},
			{"another Platform's", map[string]string{LabelPlatform: "another"}},
		} {
			t.Run(w.name+", "+holder.name, func(t *testing.T) {
				s := vclusterProjectScheme(t)
				held := heldProject(w.project, holder.labels)
				cl := fake.NewClientBuilder().WithScheme(s).WithObjects(held).Build()
				rec := events.NewFakeRecorder(4)
				r := &PlatformReconciler{Client: cl, Scheme: s, VClusterCfg: testVClusterCfg, Recorder: rec}
				err := w.write(r)
				refusal := "AppProject " + argoCDNamespace + "/" + w.project + " is not Platform " + p.Name + "'s"
				if !errors.Is(err, errProjectNotOwned) || !strings.Contains(err.Error(), refusal) {
					t.Fatalf("writing %s over one it did not write: %v, want a refusal naming the project", w.name, err)
				}
				if len(rec.Events) != 1 {
					t.Fatalf("%d events, want 1: the Warning saying why the reconcile stops", len(rec.Events))
				}
				if ev := <-rec.Events; !strings.Contains(ev, "Warning AppProjectNotOwned") || !strings.Contains(ev, refusal) {
					t.Errorf("event %q, want an AppProjectNotOwned Warning naming the project", ev)
				}
				got := readProject(ctx, t, cl, w.project)
				if !reflect.DeepEqual(got.GetLabels(), holder.labels) || got.Object["spec"].(map[string]interface{})["description"] != "held by another writer" {
					t.Errorf("the project was changed: labels %v, spec %v", got.GetLabels(), got.Object["spec"])
				}
				key := client.ObjectKey{Namespace: PlatformNamespace(p), Name: vclusterSyncServiceAccount}
				if err := cl.Get(ctx, key, &corev1.ServiceAccount{}); !apierrors.IsNotFound(err) {
					t.Errorf("the vcluster Application's ServiceAccount: %v, want none written behind a refused project", err)
				}
				if err := cl.Get(ctx, key, &rbacv1.RoleBinding{}); !apierrors.IsNotFound(err) {
					t.Errorf("the vcluster Application's RoleBinding: %v, want none written behind a refused project", err)
				}
			})
		}
	}
}

// TestWarnIfProjectNotOwned: only the ownership check's refusal raises the
// AppProjectNotOwned Warning, and the error comes back as it went in.
func TestWarnIfProjectNotOwned(t *testing.T) {
	p := syncIdentityPlatform(isolationVCluster)
	refused := errors.New("refused")
	notOwned := fmt.Errorf("ensure vcluster AppProject: %w", errProjectNotOwned)
	for _, tc := range []struct {
		name  string
		err   error
		event bool
	}{
		{"no error", nil, false},
		{"another refusal", refused, false},
		{"the ownership check's refusal, wrapped", notOwned, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := events.NewFakeRecorder(2)
			r := &PlatformReconciler{Recorder: rec}
			if got := r.warnIfProjectNotOwned(p, tc.err); got != tc.err {
				t.Errorf("returned %v, want %v unchanged", got, tc.err)
			}
			if got := len(rec.Events) == 1; got != tc.event {
				t.Errorf("%d events, want an AppProjectNotOwned Warning: %v", len(rec.Events), tc.event)
			}
		})
	}
}

// TestProjectNamesCollideWithoutTakingOver: a Platform named
// tenants-<name>-vcluster takes, as its own project's name, the name of
// Platform <name>'s vcluster project. Whichever writes first keeps the project,
// and the other's write fails, in either order.
func TestProjectNamesCollideWithoutTakingOver(t *testing.T) {
	ctx := context.Background()
	foo := syncIdentityPlatform(isolationVCluster)
	other := &platformv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Name: vclusterProjectName(foo), Namespace: foo.Namespace},
		Spec:       platformv1alpha1.PlatformSpec{Tenant: "other", Isolation: "namespace"},
	}
	if other.Name != vclusterProjectName(foo) {
		t.Fatalf("the colliding Platform's project is %q, want %q", other.Name, vclusterProjectName(foo))
	}
	vclusterProject := func(r *PlatformReconciler) error { return r.ensureVClusterSyncProject(ctx, foo, testVClusterCfg) }
	othersProject := func(r *PlatformReconciler) error { return r.ensureAppProject(ctx, other) }
	for _, tc := range []struct {
		name          string
		first, second func(*PlatformReconciler) error
		owner         string
	}{
		{"the vcluster project first", vclusterProject, othersProject, foo.Name},
		{"the other Platform's project first", othersProject, vclusterProject, other.Name},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := vclusterProjectScheme(t)
			cl := fake.NewClientBuilder().WithScheme(s).Build()
			r := &PlatformReconciler{Client: cl, Scheme: s, VClusterCfg: testVClusterCfg}
			if err := tc.first(r); err != nil {
				t.Fatalf("the first write: %v", err)
			}
			before := readProject(ctx, t, cl, other.Name)
			if err := tc.second(r); err == nil || !strings.Contains(err.Error(), "is not Platform") {
				t.Fatalf("the second write: %v, want it refused", err)
			}
			after := readProject(ctx, t, cl, other.Name)
			if after.GetLabels()[LabelPlatform] != tc.owner || !reflect.DeepEqual(before.Object["spec"], after.Object["spec"]) {
				t.Errorf("the second write changed the project: owner %q, spec %v; want Platform %s's, unchanged",
					after.GetLabels()[LabelPlatform], after.Object["spec"], tc.owner)
			}
		})
	}
}

// TestDeleteOwnedProject: teardown deletes a project the operator wrote for the
// Platform, leaves one it did not, counts a missing project or a missing Argo CD
// as gone, and reports a read it could not make.
func TestDeleteOwnedProject(t *testing.T) {
	ctx := context.Background()
	p := syncIdentityPlatform("namespace")
	s := vclusterProjectScheme(t)

	ours := heldProject(p.Name, map[string]string{LabelPlatform: p.Name})
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(ours).Build()
	r := &PlatformReconciler{Client: cl, Scheme: s}
	if err := r.deleteOwnedProject(ctx, p, p.Name); err != nil {
		t.Fatalf("deleting the Platform's own project: %v", err)
	}
	gone := &unstructured.Unstructured{}
	gone.SetGroupVersionKind(appProjectGVK)
	if err := cl.Get(ctx, client.ObjectKeyFromObject(ours), gone); !apierrors.IsNotFound(err) {
		t.Errorf("the Platform's own project is still there: %v", err)
	}
	if err := r.deleteOwnedProject(ctx, p, p.Name); err != nil {
		t.Errorf("deleting a project already gone: %v, want nil", err)
	}

	for _, labels := range []map[string]string{nil, {LabelPlatform: "another"}} {
		theirs := heldProject(p.Name, labels)
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(theirs).Build()
		r := &PlatformReconciler{Client: cl, Scheme: s}
		if err := r.deleteOwnedProject(ctx, p, p.Name); err != nil {
			t.Errorf("leaving a project labelled %v: %v, want nil", labels, err)
		}
		readProject(ctx, t, cl, p.Name)
	}

	r = &PlatformReconciler{Client: fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(noArgoCD).Build(), Scheme: s}
	if err := r.deleteOwnedProject(ctx, p, p.Name); err != nil {
		t.Errorf("with no Argo CD: %v, want nil", err)
	}

	// A project rewritten between the read and the delete, here relabelled for
	// another Platform, is not the one read, so the delete is refused and the
	// project stays.
	t.Run("a project rewritten after the read is not deleted", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(heldProject(p.Name, map[string]string{LabelPlatform: p.Name})).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					rewritten := obj.DeepCopyObject().(client.Object)
					rewritten.SetLabels(map[string]string{LabelPlatform: "another"})
					return c.Update(ctx, rewritten)
				},
			}).Build()
		r := &PlatformReconciler{Client: cl, Scheme: s}
		if err := r.deleteOwnedProject(ctx, p, p.Name); err == nil {
			t.Error("deleting a project rewritten after the read: nil, want the delete refused")
		}
		if got := readProject(ctx, t, cl, p.Name).GetLabels()[LabelPlatform]; got != "another" {
			t.Errorf("the rewritten project's label is %q, want it left as %q", got, "another")
		}
	})

	unread := errors.New("unread")
	r = &PlatformReconciler{Client: fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return unread
		},
	}).Build(), Scheme: s}
	if err := r.deleteOwnedProject(ctx, p, p.Name); !errors.Is(err, unread) || !strings.Contains(err.Error(), "read it") {
		t.Errorf("a read the operator could not make: %v, want it reported", err)
	}
}
