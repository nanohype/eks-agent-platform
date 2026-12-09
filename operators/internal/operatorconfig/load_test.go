/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package operatorconfig

import (
	"context"
	"errors"
	"sort"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
)

// fakeSSM is an in-memory awsclients.SSM. It serves GetParametersByPath from a
// map, optionally across two pages, and can inject an error. GetParameter is
// unused by Load and panics if called, so a new call site is loud.
type fakeSSM struct {
	params    map[string]string
	err       error
	paginate  bool // serve the params across two pages
	pageCalls int
	// calls counts every sweep, paginated or not. pageCalls only moves on the
	// paginated path, so a test asking "was this called at all" needs its own
	// counter rather than one that is zero for a reason unrelated to the answer.
	calls int
}

func (f *fakeSSM) GetParameter(context.Context, *ssm.GetParameterInput, ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	panic("GetParameter not used by Load")
}

func (f *fakeSSM) GetParameters(context.Context, *ssm.GetParametersInput, ...func(*ssm.Options)) (*ssm.GetParametersOutput, error) {
	panic("GetParameters not used by Load")
}

func (f *fakeSSM) GetParametersByPath(_ context.Context, in *ssm.GetParametersByPathInput, _ ...func(*ssm.Options)) (*ssm.GetParametersByPathOutput, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	prefix := aws.ToString(in.Path)
	keys := make([]string, 0, len(f.params))
	for k := range f.params {
		keys = append(keys, k)
	}
	sort.Strings(keys) // stable order so the two-page split is consistent across calls
	all := make([]ssmtypes.Parameter, 0, len(keys))
	for _, k := range keys {
		all = append(all, ssmtypes.Parameter{Name: aws.String(prefix + k), Value: aws.String(f.params[k])})
	}
	if !f.paginate {
		return &ssm.GetParametersByPathOutput{Parameters: all}, nil
	}
	f.pageCalls++
	half := len(all) / 2
	if in.NextToken == nil {
		return &ssm.GetParametersByPathOutput{Parameters: all[:half], NextToken: aws.String("next")}, nil
	}
	return &ssm.GetParametersByPathOutput{Parameters: all[half:]}, nil
}

func TestLoad_DecodesEveryKnownKeyAcrossPages(t *testing.T) {
	// One representative key per component, plus an unknown key that must be
	// ignored — proves Load's single sweep + decode wires each SSM output into
	// the right Config field.
	f := &fakeSSM{
		paginate: true,
		params: map[string]string{
			"agent-iam/operator_role_arn":               "arn:op",
			"agent-iam/tenant_iam_path":                 "/agents/",
			"agent-iam/tenant_baseline_policy_arn":      "arn:baseline",
			"agent-iam/tenant_permissions_boundary_arn": "arn:boundary",
			"model-artifacts/bucket_name":               "artifacts",
			"agent-iam/guardrail_id":                    "gr-1",
			"agent-iam/guardrail_version":               "3",
			"kill-switch/event_bus_name":                "bus",
			"cost-pipeline/athena_workgroup":            "wg",
			"cost-pipeline/athena_database":             "db",
			"cost-pipeline/cur_table_name":              "cur_table",
			"eval-runtime/runner_namespace":             "evals",
			"eval-runtime/eval_reports_bucket":          "eval-reports",
			"unrecognized/key":                          "ignored",
		},
	}
	cfg, err := Load(context.Background(), f, "dev-analytics", "development", "us-west-2")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if f.pageCalls < 2 {
		t.Errorf("expected pagination to make two calls, got %d", f.pageCalls)
	}
	// Each field must hold the value its own key carried. The values are
	// distinct, so a case arm that assigns into a sibling's field fails here.
	checks := []struct{ field, got, want string }{
		{"ClusterName", cfg.ClusterName, "dev-analytics"},
		{"OperatorRoleARN", cfg.OperatorRoleARN, "arn:op"},
		{"TenantIAMPath", cfg.TenantIAMPath, "/agents/"},
		{"TenantBaselinePolicyARN", cfg.TenantBaselinePolicyARN, "arn:baseline"},
		{"TenantPermissionsBoundaryARN", cfg.TenantPermissionsBoundaryARN, "arn:boundary"},
		{"ArtifactsBucketName", cfg.ArtifactsBucketName, "artifacts"},
		{"BaselineGuardrailID", cfg.BaselineGuardrailID, "gr-1"},
		{"BaselineGuardrailVersion", cfg.BaselineGuardrailVersion, "3"},
		{"KillSwitchEventBusName", cfg.KillSwitchEventBusName, "bus"},
		{"AthenaWorkgroup", cfg.AthenaWorkgroup, "wg"},
		{"AthenaDatabase", cfg.AthenaDatabase, "db"},
		{"CURTableName", cfg.CURTableName, "cur_table"},
		{"EvalRunnerNamespace", cfg.EvalRunnerNamespace, "evals"},
		{"EvalReportsBucket", cfg.EvalReportsBucket, "eval-reports"},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("Config.%s: got %q, want %q from SSM", c.field, c.got, c.want)
		}
	}
	if cfg.Environment != "development" || cfg.Region != "us-west-2" {
		t.Errorf("env/region: got %q/%q", cfg.Environment, cfg.Region)
	}
}

func TestLoad_RequiresClusterName(t *testing.T) {
	if _, err := Load(context.Background(), &fakeSSM{}, "", "development", "us-west-2"); err == nil {
		t.Fatal("Load must reject an empty cluster name (it keys the SSM subtree)")
	}
}

func TestLoad_PropagatesSSMError(t *testing.T) {
	f := &fakeSSM{err: errors.New("access denied")}
	if _, err := Load(context.Background(), f, "dev-analytics", "development", "us-west-2"); err == nil {
		t.Fatal("a GetParametersByPath error must abort Load")
	}
}

func TestLoad_IgnoresNilNameOrValueParameters(t *testing.T) {
	// A parameter with a nil Name or Value must be skipped, not panic.
	f := &nilParamSSM{}
	if _, err := Load(context.Background(), f, "dev-analytics", "development", "us-west-2"); err != nil {
		t.Fatalf("Load must tolerate nil-field parameters: %v", err)
	}
}

// nilParamSSM returns one well-formed parameter and two malformed ones (nil
// Name, nil Value) so the skip branch in Load is exercised.
type nilParamSSM struct{}

func (nilParamSSM) GetParameter(context.Context, *ssm.GetParameterInput, ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	panic("unused")
}

func (nilParamSSM) GetParameters(context.Context, *ssm.GetParametersInput, ...func(*ssm.Options)) (*ssm.GetParametersOutput, error) {
	panic("unused")
}

func (nilParamSSM) GetParametersByPath(_ context.Context, in *ssm.GetParametersByPathInput, _ ...func(*ssm.Options)) (*ssm.GetParametersByPathOutput, error) {
	prefix := aws.ToString(in.Path)
	return &ssm.GetParametersByPathOutput{Parameters: []ssmtypes.Parameter{
		{Name: aws.String(prefix + "agent-iam/operator_role_arn"), Value: aws.String("arn:op")},
		{Name: nil, Value: aws.String("orphan")},
		{Name: aws.String(prefix + "x"), Value: nil},
	}}, nil
}
