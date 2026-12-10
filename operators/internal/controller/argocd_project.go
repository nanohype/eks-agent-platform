/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
)

// An AppProject's name does not say who wrote it. A Platform's project takes the
// Platform's bare name, and its vcluster Application's project takes the tenant
// namespace's name and "-vcluster". So a Platform named tenants-foo-vcluster
// would share a project name with foo's vcluster project, and one named default
// or platform with the projects Argo CD and landing-zone keep. The operator
// stamps LabelPlatform on every project it writes, and writes or deletes one
// only when that label names the Platform at hand.

// errProjectNotOwned marks checkProjectOwner's refusal.
var errProjectNotOwned = errors.New("the operator overwrites no AppProject it did not write for this Platform")

// checkProjectOwner refuses an AppProject that exists under a name the operator
// derives for p, but that the operator did not write for p. An object not yet
// created, with no resourceVersion, is p's to write.
func checkProjectOwner(ap *unstructured.Unstructured, p *platformv1alpha1.Platform) error {
	if ap.GetResourceVersion() == "" {
		return nil
	}
	if owner := ap.GetLabels()[LabelPlatform]; owner != p.Name {
		return fmt.Errorf("AppProject %s/%s is not Platform %s's: its %s label is %q, and %w",
			ap.GetNamespace(), ap.GetName(), p.Name, LabelPlatform, owner, errProjectNotOwned)
	}
	return nil
}

// warnIfProjectNotOwned records a Warning event on p when err is
// checkProjectOwner's refusal, so the Platform says why its reconcile stops
// rather than the operator's log alone. It returns err unchanged.
func (r *PlatformReconciler) warnIfProjectNotOwned(p *platformv1alpha1.Platform, err error) error {
	if errors.Is(err, errProjectNotOwned) {
		r.recordWarning(p, "AppProjectNotOwned", "WriteAppProject", "%v", err)
	}
	return err
}

// deleteOwnedProject deletes the AppProject name when the operator wrote it for
// p, and leaves one another writer holds. The delete is held to the object read:
// its UID and resourceVersion preconditions refuse it if the project was
// replaced or rewritten between the read and the delete, by another Platform's
// reconcile or by hand, and the next pass reads it again.
func (r *PlatformReconciler) deleteOwnedProject(ctx context.Context, p *platformv1alpha1.Platform, name string) error {
	ap := &unstructured.Unstructured{}
	ap.SetGroupVersionKind(appProjectGVK)
	if err := r.Get(ctx, client.ObjectKey{Namespace: argoCDNamespace, Name: name}, ap); err != nil {
		if apierrors.IsNotFound(err) || isNoKindMatch(err) {
			return nil
		}
		return fmt.Errorf("read it: %w", err)
	}
	if err := checkProjectOwner(ap, p); err != nil {
		logf.FromContext(ctx).Info("leaving an AppProject the operator did not write for this Platform", "reason", err.Error())
		return nil
	}
	uid, rv := ap.GetUID(), ap.GetResourceVersion()
	if err := r.Delete(ctx, ap, client.Preconditions{UID: &uid, ResourceVersion: &rv}); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}
