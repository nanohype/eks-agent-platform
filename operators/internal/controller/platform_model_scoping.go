/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"

	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
)

// modelScopingPolicyName is the inline policy the operator reconciles onto
// every tenant (and attribution session) role. It narrows the tenant
// baseline's broad bedrock:InvokeModel* grant (landing-zone agent-iam attaches
// the baseline with Resource "*") to exactly the models the Platform's
// spec.identity declares, via an explicit Deny on everything outside the
// allowed set. Deny-only by design:
//
//   - explicit Deny overrides the baseline Allow, so the effective invoke
//     surface is spec.identity's expansion — never the wildcard;
//   - an empty spec degrades to Deny-on-everything (deny-by-default);
//   - the kill-switch lever is untouched: detaching the baseline managed
//     policy still zeroes ALL invoke instantly, because this policy grants
//     nothing on its own.
const modelScopingPolicyName = "bedrock-model-scoping"

// modelInvokeActions are the Bedrock model data-plane actions the scoping
// policy clamps. Deliberately excludes bedrock:ApplyGuardrail /
// bedrock:GetGuardrail — those authorize against guardrail ARNs, which are
// never in the allowed-model set and must not become collateral of the
// NotResource deny.
// modelInvokeActions is the set the scoping policy denies outside the tenant's
// declared models. It must cover every action the baseline's grant reaches, or
// the uncovered one is an unscoped path to any model: the baseline grants
// bedrock:InvokeModel*, and a Deny that names fewer actions than the Allow
// leaves the difference governed by the Allow alone.
//
// InvokeModelWithBidirectionalStream is the action that makes the wildcard
// matter. It is matched by InvokeModel* and reaches the same models as
// InvokeModel, so omitting it here scoped four actions and left a fifth open —
// silently, because a policy that denies four of five actions is not
// distinguishable from a correct one by reading either document alone.
var modelInvokeActions = []string{
	"bedrock:Converse",
	"bedrock:ConverseStream",
	"bedrock:InvokeModel",
	"bedrock:InvokeModelWithBidirectionalStream",
	"bedrock:InvokeModelWithResponseStream",
}

// modelFamilyExpansion maps one spec.identity.allowedModelFamilies value to
// the Bedrock model-ID prefixes it implies. FoundationModelPrefix matches
// under foundation-model/; InferenceProfilePrefix matches under
// inference-profile/ and is empty for families Bedrock publishes no
// cross-region (`us.`) inference profiles for.
type modelFamilyExpansion struct {
	FoundationModelPrefix  string
	InferenceProfilePrefix string
}

// modelFamilyExpansions is the authoritative family → ARN-prefix table. Keys
// mirror the ModelFamily vocabulary shared with @nanohype/eks-agent-core
// (schemas.ts) and the CRD enum on IdentitySpec.AllowedModelFamilies. The ARN
// shapes match how landing-zone's agent-iam component writes them:
// foundation-model ARNs region-wildcarded with no account (cross-region
// inference profiles fan out to foundation models in sibling regions),
// inference-profile ARNs region+account scoped.
var modelFamilyExpansions = map[string]modelFamilyExpansion{
	"anthropic":    {FoundationModelPrefix: "anthropic.", InferenceProfilePrefix: "us.anthropic."},
	"amazon-nova":  {FoundationModelPrefix: "amazon.nova-", InferenceProfilePrefix: "us.amazon.nova-"},
	"amazon-titan": {FoundationModelPrefix: "amazon.titan-"},
	"meta":         {FoundationModelPrefix: "meta.", InferenceProfilePrefix: "us.meta."},
	"mistral":      {FoundationModelPrefix: "mistral.", InferenceProfilePrefix: "us.mistral."},
	"cohere":       {FoundationModelPrefix: "cohere."},
	"stability":    {FoundationModelPrefix: "stability."},
}

// inferenceProfileGeoPrefixes are the geo prefixes Bedrock uses for
// cross-region inference-profile IDs. An allowedModels entry starting with
// one of these is a profile ID (e.g. us.anthropic.claude-sonnet-4-6-v1:0);
// anything else is a foundation-model ID.
var inferenceProfileGeoPrefixes = []string{"us.", "eu.", "apac.", "us-gov.", "jp.", "au.", "global."}

// modelIDPattern is the shape of a Bedrock model ID with any cross-region geo
// prefix already removed: a vendor segment, a name, and a version token. It
// mirrors the marker on Platform spec.identity.allowedModels, and exists
// because that marker is not the last word on the value.
//
// Two things it catches that the marker cannot. An entry is expanded with a
// trailing star (wildcardSuffix), so an entry that stops short of a whole model
// ID is a family prefix: "anthropic.claude" lands in the NotResource of the
// Deny as anthropic.claude*, excluding every Anthropic model the author did not
// name. And the marker's vendor class admits the longer geo tokens — "apac",
// "global", "us-gov" — as vendors, which the apiserver's RE2 engine cannot
// forbid without negative lookahead; "apac.claude-5" therefore reaches here
// parsed one way by the marker and the other way by geoPrefix. Re-deriving the
// prefix from inferenceProfileGeoPrefixes and matching the remainder makes one
// parse authoritative at the point the policy document is written.
//
// It is also the only check that runs when the CRD installed in the cluster is
// older than the operator reading it — the state a chart shipping CRDs in its
// crds/ directory leaves behind, because Helm installs those once and never
// updates them on upgrade.
var modelIDPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{2,}\.[a-z0-9][a-z0-9-]*-(v?[0-9][a-z0-9-]*)(:[0-9]+)?$`)

// arnScope carries the partition/region/account triple the expansion needs to
// mint concrete ARN patterns. Zero values wildcard the corresponding field so
// dev/test paths (no real role ARN, no configured region) stay functional.
type arnScope struct {
	Partition string
	Region    string
	AccountID string
}

func (s arnScope) partition() string { return orDefault(s.Partition, "aws") }
func (s arnScope) region() string    { return orDefault(s.Region, "*") }
func (s arnScope) account() string   { return orDefault(s.AccountID, "*") }

// foundationModelARN returns the foundation-model ARN pattern for a model-ID
// prefix. Region is wildcarded (cross-region inference profiles authorize
// against foundation-model ARNs in sibling regions) and the account field is
// empty — foundation models are AWS-owned resources.
func (s arnScope) foundationModelARN(prefix string) string {
	return fmt.Sprintf("arn:%s:bedrock:*::foundation-model/%s", s.partition(), wildcardSuffix(prefix))
}

// inferenceProfileARN returns the inference-profile ARN pattern for a
// profile-ID prefix. Profiles live in the caller's account + region.
func (s arnScope) inferenceProfileARN(prefix string) string {
	return fmt.Sprintf("arn:%s:bedrock:%s:%s:inference-profile/%s", s.partition(), s.region(), s.account(), wildcardSuffix(prefix))
}

// wildcardSuffix appends the trailing * that lets an ID pattern cover version
// suffixes (":0", "-v1:0") and dated snapshots. It is unconditional, and that
// is what makes the callers' inputs load-bearing: every caller passes either a
// prefix out of modelFamilyExpansions or a string modelIDPattern has already
// accepted, so the star always lands on a whole model ID or a whole family
// prefix. An entry carrying its own star would be a family written as a model;
// expandModelResources refuses it rather than passing it through here.
func wildcardSuffix(id string) string {
	return id + "*"
}

// arnScopeFromRole derives partition + account from an IAM role ARN
// (arn:<partition>:iam::<account>:role/...) and takes the region from the
// operator's config. Any part that can't be resolved wildcards.
func arnScopeFromRole(roleARN, region string) arnScope {
	scope := arnScope{Region: region}
	parts := strings.Split(roleARN, ":")
	if len(parts) >= 5 {
		scope.Partition = parts[1]
		scope.AccountID = parts[4]
	}
	return scope
}

// expandModelResources turns spec.identity's model declaration into the
// Bedrock ARN patterns the tenant role may invoke:
//
//   - AllowedModels entries expand individually, each checked against
//     modelIDPattern first. A geo-prefixed entry (us.…, eu.…, apac.…) is a
//     cross-region inference-profile ID and yields its profile ARN plus the
//     underlying foundation-model ARN (the profile fans invocations out to
//     foundation models, so both are required). A bare model ID yields its
//     foundation-model ARN plus the `us.` profile ARN it implies.
//   - AllowedModelFamilies entries expand through modelFamilyExpansions:
//     every family yields its foundation-model prefix ARN, and families with
//     cross-region profiles also yield the `us.` profile prefix ARN.
//
// AllowedModels and AllowedModelFamilies are mutually exclusive at admission
// (CEL rule on IdentitySpec); explicit models therefore always scope tighter
// than a family. An empty spec returns nil — the caller renders that as a
// deny-everything policy. Unknown families are an error, not a silent skip:
// silently dropping a family would widen nothing but would let a typo ship a
// deny-by-default Platform whose owner believes models were granted. A model
// entry that is not a whole model ID is an error for the opposite reason —
// dropping it would narrow, but expanding it widens, and neither is what the
// author asked for.
func expandModelResources(identity platformv1alpha1.IdentitySpec, scope arnScope) ([]string, error) {
	set := map[string]struct{}{}

	if len(identity.AllowedModels) > 0 {
		for _, m := range identity.AllowedModels {
			m = strings.TrimSpace(m)
			if m == "" {
				continue
			}
			geo := geoPrefix(m)
			body := strings.TrimPrefix(m, geo)
			if !modelIDPattern.MatchString(body) {
				return nil, fmt.Errorf("allowed model %q is not a Bedrock model ID (<vendor>.<name>-<version>, optionally behind one of %s); the expansion appends a wildcard, so a shorter entry excludes every model beneath it from the Deny", m, strings.Join(inferenceProfileGeoPrefixes, ", "))
			}
			if geo != "" {
				set[scope.inferenceProfileARN(m)] = struct{}{}
				set[scope.foundationModelARN(body)] = struct{}{}
				continue
			}
			set[scope.foundationModelARN(m)] = struct{}{}
			set[scope.inferenceProfileARN("us."+m)] = struct{}{}
		}
	} else {
		for _, f := range identity.AllowedModelFamilies {
			f = strings.TrimSpace(f)
			if f == "" {
				continue
			}
			exp, ok := modelFamilyExpansions[f]
			if !ok {
				return nil, fmt.Errorf("unknown model family %q; known families: %s", f, strings.Join(knownModelFamilies(), ", "))
			}
			set[scope.foundationModelARN(exp.FoundationModelPrefix)] = struct{}{}
			if exp.InferenceProfilePrefix != "" {
				set[scope.inferenceProfileARN(exp.InferenceProfilePrefix)] = struct{}{}
			}
		}
	}

	if len(set) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(set))
	for arn := range set {
		out = append(out, arn)
	}
	sort.Strings(out)
	return out, nil
}

// geoPrefix returns the matched cross-region geo prefix ("us.", "eu.", …) of
// an allowedModels entry, or "" when the entry is a plain model ID.
func geoPrefix(id string) string {
	for _, p := range inferenceProfileGeoPrefixes {
		if strings.HasPrefix(id, p) {
			return p
		}
	}
	return ""
}

// knownModelFamilies lists the family vocabulary sorted, for error messages.
func knownModelFamilies() []string {
	out := make([]string, 0, len(modelFamilyExpansions))
	for f := range modelFamilyExpansions {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

// policyStatement / policyDocument are minimal ordered types so the rendered
// JSON is deterministic — the idempotency compare in
// ensureModelScopingPolicy depends on stable serialization.
type policyStatement struct {
	Sid         string   `json:"Sid"`
	Effect      string   `json:"Effect"`
	Action      []string `json:"Action"`
	Resource    []string `json:"Resource,omitempty"`
	NotResource []string `json:"NotResource,omitempty"`
	// Condition is the IAM condition block (operator -> condition-key -> value).
	// omitempty keeps a statement that sets none free of an empty Condition key.
	// Single scalar values match how IAM returns them from GetRolePolicy, so the
	// structural compare in policyDocEqual stays stable across reconciles.
	Condition map[string]map[string]string `json:"Condition,omitempty"`
}

type policyDocument struct {
	Version   string            `json:"Version"`
	Statement []policyStatement `json:"Statement"`
}

// modelScopingPolicyDoc renders the scoping document for an expanded
// resource set. Non-empty: deny the invoke actions on everything OUTSIDE the
// set (the baseline's wildcard Allow is thereby narrowed to exactly the
// set). Empty: deny the invoke actions everywhere — a Platform that declares
// no models can invoke none, regardless of what the baseline grants.
func modelScopingPolicyDoc(resources []string) (string, error) {
	stmt := policyStatement{
		Sid:      "DenyAllBedrockInvoke",
		Effect:   "Deny",
		Action:   modelInvokeActions,
		Resource: []string{"*"},
	}
	if len(resources) > 0 {
		stmt = policyStatement{
			Sid:         "DenyUnscopedBedrockInvoke",
			Effect:      "Deny",
			Action:      modelInvokeActions,
			NotResource: resources,
		}
	}
	b, err := json.Marshal(policyDocument{Version: "2012-10-17", Statement: []policyStatement{stmt}})
	if err != nil {
		return "", fmt.Errorf("marshal model scoping policy: %w", err) //coverage:ignore json.Marshal of a policyDocument of string fields cannot fail
	}
	return string(b), nil
}

// ensureModelScopingPolicy reconciles the bedrock-model-scoping inline policy
// on a role. Idempotent: reads the current document via GetRolePolicy and
// writes only on drift, so a converged Platform costs one read per reconcile.
// Callers MUST NOT invoke this on a suspended role — ensureIamRole's
// suspension short-circuit returns before reaching it, keeping the operator
// observe-only while the kill-switch marker is set.
func (r *PlatformReconciler) ensureModelScopingPolicy(ctx context.Context, roleName, roleARN string, identity platformv1alpha1.IdentitySpec, cfg IAMConfig) error {
	if r.IAM == nil {
		return nil
	}
	resources, err := expandModelResources(identity, arnScopeFromRole(roleARN, cfg.Region))
	if err != nil {
		return fmt.Errorf("expand allowed models for role %s: %w", roleName, err)
	}
	desired, err := modelScopingPolicyDoc(resources)
	if err != nil {
		return err //coverage:ignore only reachable if json.Marshal fails, which it cannot for this document
	}

	getOut, getErr := r.IAM.GetRolePolicy(ctx, &iam.GetRolePolicyInput{
		RoleName:   aws.String(roleName),
		PolicyName: aws.String(modelScopingPolicyName),
	})
	if getErr == nil && getOut != nil && policyDocEqual(aws.ToString(getOut.PolicyDocument), desired) {
		return nil
	}
	if getErr != nil && !isIAMNotFound(getErr) {
		return fmt.Errorf("iam GetRolePolicy %s/%s: %w", roleName, modelScopingPolicyName, getErr)
	}

	if _, err := r.IAM.PutRolePolicy(ctx, &iam.PutRolePolicyInput{
		RoleName:       aws.String(roleName),
		PolicyName:     aws.String(modelScopingPolicyName),
		PolicyDocument: aws.String(desired),
	}); err != nil {
		return fmt.Errorf("iam PutRolePolicy %s/%s: %w", roleName, modelScopingPolicyName, err)
	}
	recordInlinePolicyPut(ctx, roleName, modelScopingPolicyName)
	return nil
}

// policyDocEqual compares two policy documents structurally. IAM returns
// GetRolePolicy documents URL-encoded; decode, then compare the unmarshalled
// forms so key order and whitespace never force a spurious PutRolePolicy.
func policyDocEqual(current, desired string) bool {
	if decoded, err := url.QueryUnescape(current); err == nil {
		current = decoded
	}
	var a, b any
	if err := json.Unmarshal([]byte(current), &a); err != nil {
		return false
	}
	if err := json.Unmarshal([]byte(desired), &b); err != nil {
		return false
	}
	return reflect.DeepEqual(a, b)
}

// inlinePolicyHoldings is one reconcile's record of the inline policies on the
// roles it touches: for each role it has listed, the names of the inline
// policies that role holds. heldInlinePolicies lists a role the first time the
// reconcile asks about it and answers from the record after that, so once a
// list has answered for a role the reconcile does not list it again, however
// many of its policies are looked up. The reconcile's own writes keep the
// record current: a PutRolePolicy adds its name (recordInlinePolicyPut) and a
// DeleteRolePolicy removes it (deleteHeldInlinePolicy).
//
// Reconcile carries one on the context it hands down (withInlinePolicyHoldings).
// A reconcile runs its steps one after another, so the record holds no lock.
type inlinePolicyHoldings map[string]map[string]struct{}

// inlinePolicyHoldingsKey is the context key an inlinePolicyHoldings travels
// under.
type inlinePolicyHoldingsKey struct{}

// withInlinePolicyHoldings returns ctx carrying an empty inlinePolicyHoldings.
func withInlinePolicyHoldings(ctx context.Context) context.Context {
	return context.WithValue(ctx, inlinePolicyHoldingsKey{}, inlinePolicyHoldings{})
}

// inlinePolicyHoldingsFrom returns the record ctx carries. A context carrying
// none gets a fresh, empty record that the caller drops when it returns, so a
// helper called outside Reconcile lists the role it asks about on every call.
func inlinePolicyHoldingsFrom(ctx context.Context) inlinePolicyHoldings {
	if h, ok := ctx.Value(inlinePolicyHoldingsKey{}).(inlinePolicyHoldings); ok {
		return h
	}
	return inlinePolicyHoldings{}
}

// heldInlinePolicies returns the names of the inline policies roleName holds,
// from the reconcile's inlinePolicyHoldings. The first call for a role reads
// every page of ListRolePolicies and records the names. NoSuchEntity, on any
// page, records the role as holding none, since a role that does not exist
// holds no policy. Any other list error is returned and records nothing, so a
// later call lists the role again.
//
// The map returned is the record's own entry for the role; a caller that
// deletes or writes a policy updates it through deleteHeldInlinePolicy and
// recordInlinePolicyPut.
func (r *PlatformReconciler) heldInlinePolicies(ctx context.Context, roleName string) (map[string]struct{}, error) {
	holdings := inlinePolicyHoldingsFrom(ctx)
	if held, ok := holdings[roleName]; ok {
		return held, nil
	}
	held := map[string]struct{}{}
	var marker *string
	for {
		listOut, err := r.IAM.ListRolePolicies(ctx, &iam.ListRolePoliciesInput{
			RoleName: aws.String(roleName),
			Marker:   marker,
		})
		if isIAMNotFound(err) {
			clear(held)
			break
		}
		if err != nil {
			return nil, fmt.Errorf("iam ListRolePolicies %s: %w", roleName, err)
		}
		for _, name := range listOut.PolicyNames {
			held[name] = struct{}{}
		}
		if !listOut.IsTruncated || listOut.Marker == nil {
			break
		}
		marker = listOut.Marker
	}
	holdings[roleName] = held
	return held, nil
}

// deleteHeldInlinePolicy deletes policyName from roleName and removes it from
// held, the record's entry for the role. NoSuchEntity counts as deleted: the
// policy, or the role, went between the list and the delete. Any other error
// is returned and leaves the name in held.
func (r *PlatformReconciler) deleteHeldInlinePolicy(ctx context.Context, roleName, policyName string, held map[string]struct{}) error {
	if _, err := r.IAM.DeleteRolePolicy(ctx, &iam.DeleteRolePolicyInput{
		RoleName:   aws.String(roleName),
		PolicyName: aws.String(policyName),
	}); err != nil && !isIAMNotFound(err) {
		return fmt.Errorf("iam DeleteRolePolicy %s/%s: %w", roleName, policyName, err)
	}
	delete(held, policyName)
	return nil
}

// recordInlinePolicyPut adds policyName to the reconcile's record for roleName
// after a PutRolePolicy has written it. A role the record has not listed stays
// unlisted, because an entry is always a whole listing and never only the
// names this reconcile wrote.
func recordInlinePolicyPut(ctx context.Context, roleName, policyName string) {
	if held, ok := inlinePolicyHoldingsFrom(ctx)[roleName]; ok {
		held[policyName] = struct{}{}
	}
}

// deleteInlinePolicies removes every inline policy from a role — IAM refuses
// DeleteRole while inline policies remain, so detachAndDeleteRole runs this
// between detaching the role's managed policies and deleting it. The names
// come from the reconcile's record (heldInlinePolicies) and are deleted in name
// order. Tolerates NotFound at every step (role already gone, policy raced
// away) so re-runs are safe no-ops.
func (r *PlatformReconciler) deleteInlinePolicies(ctx context.Context, roleName string) error {
	held, err := r.heldInlinePolicies(ctx, roleName)
	if err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(held)) {
		if err := r.deleteHeldInlinePolicy(ctx, roleName, name, held); err != nil {
			return err
		}
	}
	return nil
}

// modelScopeConditionReason returns the machine-readable reason for the
// ModelAccessScoped status condition.
func modelScopeConditionReason(identity platformv1alpha1.IdentitySpec) string {
	if len(identity.AllowedModels) > 0 || len(identity.AllowedModelFamilies) > 0 {
		return "Scoped"
	}
	return "DenyByDefault"
}

// modelScopeConditionMessage renders the human-readable summary the
// ModelAccessScoped status condition carries.
func modelScopeConditionMessage(identity platformv1alpha1.IdentitySpec) string {
	if len(identity.AllowedModels) > 0 {
		return fmt.Sprintf("bedrock invoke scoped to models [%s]", strings.Join(identity.AllowedModels, ", "))
	}
	if len(identity.AllowedModelFamilies) > 0 {
		return fmt.Sprintf("bedrock invoke scoped to model families [%s]", strings.Join(identity.AllowedModelFamilies, ", "))
	}
	return "no allowed models declared; all bedrock invoke denied"
}
