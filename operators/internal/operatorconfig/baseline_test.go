/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package operatorconfig

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
)

const testCluster = "dev-analytics"

// paramSSM is an in-memory awsclients.SSM for the readers that name their
// keys. It serves GetParameter and GetParameters from params, keyed by the
// name under the cluster prefix: a key it does not hold is ParameterNotFound to
// GetParameter and an invalid parameter to GetParameters, a key in errs fails
// the call, and a key in bare comes back with no value. It records every name
// asked for, and each GetParameters call's names. GetParametersByPath is
// unused by these readers and panics if called, so a new call site is loud.
type paramSSM struct {
	params map[string]string
	errs   map[string]error
	bare   map[string]bool
	asked  []string
	calls  [][]string
}

func (f *paramSSM) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	name := aws.ToString(in.Name)
	f.asked = append(f.asked, name)
	if !aws.ToBool(in.WithDecryption) {
		return nil, errors.New("read without decryption: a SecureString would come back as ciphertext")
	}
	key := strings.TrimPrefix(name, clusterPrefix(testCluster))
	if err := f.errs[key]; err != nil {
		return nil, err
	}
	if f.bare[key] {
		return &ssm.GetParameterOutput{}, nil
	}
	value, ok := f.params[key]
	if !ok {
		return nil, &ssmtypes.ParameterNotFound{Message: aws.String("parameter " + name + " not found")}
	}
	return &ssm.GetParameterOutput{Parameter: &ssmtypes.Parameter{Name: in.Name, Value: aws.String(value)}}, nil
}

func (f *paramSSM) GetParameters(_ context.Context, in *ssm.GetParametersInput, _ ...func(*ssm.Options)) (*ssm.GetParametersOutput, error) {
	f.calls = append(f.calls, slices.Clone(in.Names))
	f.asked = append(f.asked, in.Names...)
	if !aws.ToBool(in.WithDecryption) {
		return nil, errors.New("read without decryption: a SecureString would come back as ciphertext")
	}
	out := &ssm.GetParametersOutput{}
	for _, name := range in.Names {
		key := strings.TrimPrefix(name, clusterPrefix(testCluster))
		if err := f.errs[key]; err != nil {
			return nil, err
		}
		if f.bare[key] {
			out.Parameters = append(out.Parameters, ssmtypes.Parameter{Name: aws.String(name)})
			continue
		}
		value, ok := f.params[key]
		if !ok {
			out.InvalidParameters = append(out.InvalidParameters, name)
			continue
		}
		out.Parameters = append(out.Parameters, ssmtypes.Parameter{Name: aws.String(name), Value: aws.String(value)})
	}
	return out, nil
}

func (f *paramSSM) GetParametersByPath(context.Context, *ssm.GetParametersByPathInput, ...func(*ssm.Options)) (*ssm.GetParametersByPathOutput, error) {
	panic("GetParametersByPath not used by the readers that name their keys")
}

func TestBaselineGuardrail_ReadsBothKeysUnderTheClusterPrefix(t *testing.T) {
	f := &paramSSM{params: map[string]string{
		"agent-iam/guardrail_id":      "gr-abc",
		"agent-iam/guardrail_version": "4",
		"agent-iam/operator_role_arn": "arn:op",
	}}
	id, version, err := BaselineGuardrail(context.Background(), f, testCluster)
	if err != nil {
		t.Fatalf("BaselineGuardrail: %v", err)
	}
	if id != "gr-abc" || version != "4" {
		t.Errorf("baseline: got (%q, %q), want (gr-abc, 4)", id, version)
	}
	want := [][]string{{
		"/eks-agent-platform/dev-analytics/agent-iam/guardrail_id",
		"/eks-agent-platform/dev-analytics/agent-iam/guardrail_version",
	}}
	if !reflect.DeepEqual(f.calls, want) {
		t.Errorf("GetParameters calls %v, want exactly one naming %v", f.calls, want[0])
	}
}

// TestBaselineGuardrail_AgreesWithLoad: the re-read and the startup sweep
// decode the same parameters to the same baseline, published in full, in
// part, as the draft, or not at all.
func TestBaselineGuardrail_AgreesWithLoad(t *testing.T) {
	for _, published := range []map[string]string{
		{"agent-iam/guardrail_id": "gr-abc", "agent-iam/guardrail_version": "4"},
		{"agent-iam/guardrail_id": "gr-abc"},
		{"agent-iam/guardrail_id": "gr-abc", "agent-iam/guardrail_version": "DRAFT"},
		{},
	} {
		cfg, err := Load(context.Background(), &fakeSSM{params: published}, testCluster, "development", "us-west-2")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		id, version, err := BaselineGuardrail(context.Background(), &paramSSM{params: published}, testCluster)
		if err != nil {
			t.Fatalf("BaselineGuardrail: %v", err)
		}
		if id != cfg.BaselineGuardrailID || version != cfg.BaselineGuardrailVersion {
			t.Errorf("published %v: the re-read decoded (%q, %q), Load (%q, %q)",
				published, id, version, cfg.BaselineGuardrailID, cfg.BaselineGuardrailVersion)
		}
	}
}

// TestBaselineGuardrail_AKeyWithNoValueReadsEmpty: a parameter SSM answers
// with no value is read as unpublished, not as an error, and so is one SSM
// reports as invalid, the way GetParameters answers a name it does not hold.
func TestBaselineGuardrail_AKeyWithNoValueReadsEmpty(t *testing.T) {
	f := &paramSSM{
		params: map[string]string{"agent-iam/guardrail_id": "gr-abc"},
		bare:   map[string]bool{"agent-iam/guardrail_version": true},
	}
	id, version, err := BaselineGuardrail(context.Background(), f, testCluster)
	if err != nil || id != "gr-abc" || version != "" {
		t.Errorf("got (%q, %q, %v), want (gr-abc, \"\", nil)", id, version, err)
	}
	id, version, err = BaselineGuardrail(context.Background(), &paramSSM{params: map[string]string{"agent-iam/guardrail_version": "4"}}, testCluster)
	if err != nil || id != "" || version != "4" {
		t.Errorf("only the version published: got (%q, %q, %v), want (\"\", 4, nil)", id, version, err)
	}
}

// TestBaselineGuardrail_AnyOtherErrorFailsTheRead: a failure of the call says
// nothing about the guardrail, so the read returns no half of a baseline, and
// the error names the parameters it could not read.
func TestBaselineGuardrail_AnyOtherErrorFailsTheRead(t *testing.T) {
	denied := errors.New("AccessDeniedException")
	f := &paramSSM{
		params: map[string]string{"agent-iam/guardrail_id": "gr-abc", "agent-iam/guardrail_version": "4"},
		errs:   map[string]error{"agent-iam/guardrail_version": denied},
	}
	id, version, err := BaselineGuardrail(context.Background(), f, testCluster)
	if !errors.Is(err, denied) {
		t.Fatalf("got error %v, want it to wrap %v", err, denied)
	}
	if id != "" || version != "" {
		t.Errorf("a failed read returned (%q, %q), want nothing", id, version)
	}
	if !strings.Contains(err.Error(), "/eks-agent-platform/dev-analytics/agent-iam/guardrail_version") {
		t.Errorf("the error must name the parameter: %v", err)
	}
}

func TestBaselineGuardrail_RequiresClusterName(t *testing.T) {
	f := &paramSSM{}
	if _, _, err := BaselineGuardrail(context.Background(), f, ""); err == nil {
		t.Fatal("an empty cluster name must be refused (it keys the SSM subtree)")
	}
	if len(f.asked) != 0 {
		t.Errorf("refused without reading, but read %v", f.asked)
	}
}

// TestAMPEndpoint_ReadsItsOneKey pins AMPEndpoint on the read it shares with
// BaselineGuardrail: the one key, "" while it is unpublished, and an error that
// names the parameter for any other failure.
func TestAMPEndpoint_ReadsItsOneKey(t *testing.T) {
	const url = "https://aps-workspaces.us-west-2.amazonaws.com/workspaces/ws-1/"
	f := &paramSSM{params: map[string]string{ampEndpointKey: url}}
	got, err := AMPEndpoint(context.Background(), f, testCluster, "development", "us-west-2")
	if err != nil || got != url {
		t.Errorf("published: got (%q, %v), want (%q, nil)", got, err, url)
	}
	if want := []string{"/eks-agent-platform/dev-analytics/managed-monitoring/amp_endpoint"}; !slices.Equal(f.asked, want) {
		t.Errorf("read %v, want exactly %v", f.asked, want)
	}

	if got, err := AMPEndpoint(context.Background(), &paramSSM{}, testCluster, "development", "us-west-2"); err != nil || got != "" {
		t.Errorf("unpublished: got (%q, %v), want (\"\", nil)", got, err)
	}

	throttled := errors.New("ThrottlingException")
	_, err = AMPEndpoint(context.Background(), &paramSSM{errs: map[string]error{ampEndpointKey: throttled}}, testCluster, "development", "us-west-2")
	if !errors.Is(err, throttled) || !strings.Contains(err.Error(), ampEndpointKey) {
		t.Errorf("a failed read: got %v, want it to wrap %v and name the parameter", err, throttled)
	}

	if _, err := AMPEndpoint(context.Background(), &paramSSM{}, "", "development", "us-west-2"); err == nil {
		t.Error("an empty cluster name must be refused")
	}
}
