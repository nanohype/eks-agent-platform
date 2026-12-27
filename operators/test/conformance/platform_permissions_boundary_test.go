/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package conformance

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"

	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
	"github.com/nanohype/eks-agent-platform/operators/test/awsfake"
)

// TestPlatformReconciler_PublishesTheConfiguredPermissionsBoundary: an audit compares
// status.permissionsBoundaryArn with the boundary on the tenant role, so the field holds
// what the operator is configured with, whatever the role carries. Read from the role,
// the two would always match.
func TestPlatformReconciler_PublishesTheConfiguredPermissionsBoundary(t *testing.T) {
	const (
		configured = "arn:aws:iam::123456789012:policy/configured"
		changed    = "arn:aws:iam::123456789012:policy/changed"
		another    = "arn:aws:iam::123456789012:policy/another"
	)
	for name, tc := range map[string]struct {
		// seeded is whether the role is there before the operator's first pass.
		seeded bool
		onRole string
	}{
		"on the role the operator creates": {onRole: configured},
		"on a role that carries another":   {seeded: true, onRole: another},
		"on a role that carries none":      {seeded: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			ensureNs(ctx, t)
			iamFake := awsfake.NewIAM()
			r := newScopingReconciler(iamFake)
			p := scopingPlatform(ctx, t, platformv1alpha1.IdentitySpec{AllowedModelFamilies: []string{"anthropic"}})
			if tc.seeded {
				role := iamFake.SeedRoleAtPath(tenantIAMPath, tenantRoleFor(p))
				if tc.onRole != "" {
					role.PermissionsBoundary = &iamtypes.AttachedPermissionsBoundary{PermissionsBoundaryArn: aws.String(tc.onRole)}
				}
			}
			publishes := func(want string) {
				t.Helper()
				r.IAMCfg.TenantPermissionsBoundaryARN = want
				reconcileIAM(ctx, t, r, p)
				var onRole string
				if boundary := iamFake.Roles[tenantRoleFor(p)].PermissionsBoundary; boundary != nil {
					onRole = aws.ToString(boundary.PermissionsBoundaryArn)
				}
				if onRole != tc.onRole {
					t.Fatalf("the tenant role carries the boundary %q, want %q", onRole, tc.onRole)
				}
				if got := getPlatform(ctx, t, p.Namespace, p.Name).Status.PermissionsBoundaryArn; got != want {
					t.Errorf("status.permissionsBoundaryArn: got %q want the configured %q", got, want)
				}
			}
			publishes(configured)

			// An operator started with another boundary publishes that one, with no edit
			// to the Platform and while the kill-switch holds its role.
			role := iamFake.Roles[tenantRoleFor(p)]
			role.Tags = append(role.Tags, iamtypes.Tag{Key: aws.String("platform.nanohype.dev/suspended"), Value: aws.String("true")})
			publishes(changed)
		})
	}
}
