/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// TestNoOtherSettingChangesAPolicy: the record is of one Platform, one fleet, one
// sandbox pool and one session. A rule a renderer opens for a setting none of them
// has leaves the record as it is, and a test that reaches the rule's lines need not
// say what they open. So each setting of the four is given every other value its CRD
// lists, or one of its type where the CRD lists none, one setting at a time, and the
// policies stay those on record. The settings are read from the CRDs, so one added to
// the API is held here with no edit.
//
// Three of a Platform's settings are what its egress is built from: its datastores,
// its capabilities and the secrets it reads. The record's Platform declares all that
// each can open, so a Platform that declares something else opens no more. Nor does one
// that declares none of the three, whose rules for them have to go: left with an empty
// list of names or ports, a rule names no limit.
func TestNoOtherSettingChangesAPolicy(t *testing.T) {
	declared := []string{"datastores", "identity.capabilities", "identity.directSecretReads"}
	onEachEngineAndTier(t, func(t *testing.T, engine, isolation string) {
		t.Parallel()
		run := restoredPolicies(t, engine, isolation)
		recorded := unlabelled(policiesOnRecord(t, engine, isolation))
		for _, obj := range []client.Object{run.platform, run.fleet, run.pool, run.session} {
			gvk, err := run.host.GroupVersionKindFor(obj)
			if err != nil {
				t.Fatal(err)
			}
			setSpec := func(spec any) any {
				live := &unstructured.Unstructured{}
				live.SetGroupVersionKind(gvk)
				if err := run.host.Get(context.Background(), client.ObjectKeyFromObject(obj), live); err != nil {
					t.Fatal(err)
				}
				was := live.Object["spec"]
				if spec != nil {
					live.Object["spec"] = runtime.DeepCopyJSONValue(spec)
					if err := run.host.Update(context.Background(), live); err != nil {
						t.Fatalf("%s %v: %v", gvk.Kind, spec, err)
					}
				}
				return was
			}
			spec := setSpec(nil)
			others := otherValues(crdSchema(t, gvk.Kind).Properties["spec"], "", spec)
			if gvk.Kind == "Platform" {
				none := runtime.DeepCopyJSON(spec.(map[string]any))
				for _, path := range declared {
					unstructured.RemoveNestedField(none, strings.Split(path, ".")...)
				}
				others = append(others, otherValue{path: strings.Join(declared, ", "), whole: none})
			}
			tried := 0
			for _, other := range others {
				want := recorded
				switch {
				case other.path == "isolation" || strings.HasPrefix(other.path, "platformRef"):
					// The record holds each tier, and a workload that names another
					// Platform is not this one's.
					continue
				case other.path == "apiKeySecret" && other.set == nil:
					// A pool with no API key runs no metrics bridge.
					want = without(recorded, []string{metricsBridgeName(run.pool)})
				}
				tried++
				setSpec(other.whole)
				openPolicies(t, run.host)
				// A value the operator refuses is reported on the object it is on, and the
				// policies are put back all the same.
				_ = run.pass()
				same := reflect.DeepEqual
				if slices.ContainsFunc(declared, func(path string) bool {
					return strings.HasPrefix(other.path, path) || strings.HasPrefix(path, other.path)
				}) {
					same = opensNoMore
				}
				for _, difference := range policyDifferences(t, unlabelled(writtenPolicies(t, run.host)), want, same) {
					t.Errorf("a %s whose %s is %v: %s", gvk.Kind, other.path, other.set, difference)
				}
			}
			if tried == 0 {
				t.Errorf("no setting of a %s was changed", gvk.Kind)
			}
			setSpec(spec)
		}
	})
}

// TestAnotherRegionChangesNamesAlone: the record is of an operator set up for one AWS
// region, which its policies name AWS by. Set up for another, it writes the same
// policies with that region's name in each place, and nothing more. The others are the
// region AWS's global services answer from, an ordinary one, and one in each of AWS's
// other partitions.
func TestAnotherRegionChangesNamesAlone(t *testing.T) {
	for _, another := range []string{"us-east-1", "eu-central-1", "us-gov-west-1", "cn-north-1"} {
		t.Run(another, func(t *testing.T) {
			onEachEngineAndTier(t, func(t *testing.T, engine, isolation string) {
				run := newPolicyRun(t, engine, isolation)
				recorded := run.platforms.IAMCfg.Region
				run.platforms.IAMCfg.Region, run.fleets.Region = another, another
				if err := run.pass(); err != nil {
					t.Fatal(err)
				}
				want := policiesOnRecord(t, engine, isolation)
				named := 0
				for name, policy := range want {
					body := asYAML(t, policy)
					named += strings.Count(body, recorded)
					var elsewhere map[string]any
					if err := yaml.UnmarshalStrict([]byte(strings.ReplaceAll(body, recorded, another)), &elsewhere); err != nil {
						t.Fatal(err)
					}
					want[name] = asWritten(t, elsewhere)
				}
				if engine == NetworkEngineCilium && named == 0 {
					t.Fatalf("no policy on record names %s", recorded)
				}
				comparePolicies(t, writtenPolicies(t, run.host), want)
			})
		})
	}
}

// unlabelled is a set of policies without their labels, which carry a Platform's
// tenant and persona.
func unlabelled(policies map[string]map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for name, policy := range policies {
		out[name] = runtime.DeepCopyJSON(policy)
		unstructured.RemoveNestedField(out[name], "metadata", "labels")
	}
	return out
}

// opensNoMore reports whether one policy is another with nothing added: the same, or
// with fewer items in a list. A list in a rule opens what any item of it names, and
// one that is empty or missing opens everything, so neither counts.
func opensNoMore(got, than any) bool {
	switch than := than.(type) {
	case []any:
		got, ok := got.([]any)
		return ok && (len(got) > 0 || len(than) == 0) && !slices.ContainsFunc(got, func(item any) bool {
			return !slices.ContainsFunc(than, func(wider any) bool { return opensNoMore(item, wider) })
		})
	case map[string]any:
		got, ok := got.(map[string]any)
		return ok && maps.EqualFunc(got, than, opensNoMore)
	}
	return reflect.DeepEqual(got, than)
}

// otherValue is a value with one setting in it changed.
type otherValue struct {
	// path is the setting, and set what it is changed to, or nil where it is dropped.
	path string
	set  any
	// whole is the value that holds the setting.
	whole any
}

// otherValues returns what a field can be, by its schema, other than what it is now:
// every value the schema lists, one of its type where it lists none, and nothing at
// all. An object is changed in one field at a time, and a list is cut to its first
// item and that item changed.
func otherValues(schema schemaNode, path string, now any) []otherValue {
	var out []otherValue
	switch {
	case len(schema.Properties) > 0:
		object, _ := now.(map[string]any)
		for _, name := range slices.Sorted(maps.Keys(schema.Properties)) {
			for _, field := range otherValues(schema.Properties[name], strings.TrimPrefix(path+"."+name, "."), object[name]) {
				changed := map[string]any{}
				maps.Copy(changed, object)
				if changed[name] = field.whole; field.whole == nil {
					delete(changed, name)
				}
				out = append(out, otherValue{path: field.path, set: field.set, whole: changed})
			}
		}
	case schema.Items != nil:
		var first any
		if list, _ := now.([]any); len(list) > 0 {
			first = list[0]
		}
		for _, item := range otherValues(*schema.Items, path+"[]", first) {
			if item.whole != nil {
				out = append(out, otherValue{path: item.path, set: item.set, whole: []any{item.whole}})
			}
		}
	default:
		values := schema.Enum
		switch {
		case len(values) > 0:
		case schema.AdditionalProperties != nil:
			values = []any{map[string]any{"cpu": "1"}}
		case schema.Type == "boolean":
			values = []any{true, false}
		case schema.Type == "integer":
			values = []any{int64(1), int64(2)}
		default:
			values = []any{"1"}
		}
		for _, value := range values {
			if !reflect.DeepEqual(value, now) {
				out = append(out, otherValue{path: path, set: value, whole: value})
			}
		}
	}
	if now != nil && path != "" {
		out = append(out, otherValue{path: path})
	}
	return out
}

// TestOtherValuesReachEverySetting holds the walk to each kind of field a CRD has: one
// with listed values, one of each type, and one inside an object or a list, whether or
// not the object being changed has it.
func TestOtherValuesReachEverySetting(t *testing.T) {
	text, number, flag := schemaNode{Type: "string"}, schemaNode{Type: "integer"}, schemaNode{Type: "boolean"}
	schema := schemaNode{Properties: map[string]schemaNode{
		"persona":   {Type: "string", Enum: []any{"ops", "eng"}},
		"replicas":  number,
		"enabled":   flag,
		"limits":    {Type: "object", AdditionalProperties: &text},
		"unset":     {Properties: map[string]schemaNode{"name": text}},
		"agents":    {Items: &schemaNode{Properties: map[string]schemaNode{"image": text, "name": text}}},
		"addresses": {Items: &text},
	}}
	now := map[string]any{
		"persona": "ops",
		"enabled": true,
		"agents":  []any{map[string]any{"name": "a"}, map[string]any{"name": "b"}},
	}
	got := map[string]any{}
	for _, other := range otherValues(schema, "", now) {
		spec := other.whole.(map[string]any)
		first, _, _ := strings.Cut(strings.ReplaceAll(other.path, "[]", ""), ".")
		got[fmt.Sprintf("%s=%v", other.path, other.set)] = spec[first]
	}
	want := map[string]any{
		"persona=eng":         "eng",
		"persona=<nil>":       nil,
		"replicas=1":          int64(1),
		"replicas=2":          int64(2),
		"enabled=false":       false,
		"enabled=<nil>":       nil,
		"limits=map[cpu:1]":   map[string]any{"cpu": "1"},
		"unset.name=1":        map[string]any{"name": "1"},
		"agents[].image=1":    []any{map[string]any{"name": "a", "image": "1"}},
		"agents[].name=1":     []any{map[string]any{"name": "1"}},
		"agents[].name=<nil>": []any{map[string]any{}},
		"agents=<nil>":        nil,
		"addresses[]=1":       []any{"1"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the other values are %v, want %v", got, want)
	}
	if !reflect.DeepEqual(now["agents"], []any{map[string]any{"name": "a"}, map[string]any{"name": "b"}}) {
		t.Errorf("the value being changed was written to: %v", now)
	}
}

// TestOpensNoMoreAdmitsNothingAdded: a policy with fewer names or ports opens no more
// than the whole, and one with another name, another port, no port or no peer does.
func TestOpensNoMoreAdmitsNothingAdded(t *testing.T) {
	names := func(hosts ...any) map[string]any { return map[string]any{"toFQDNs": hosts, "ports": []any{"443"}} }
	recorded := []any{names("s3", "sqs"), map[string]any{"ports": []any{"5432", "6379"}}}
	for name, tc := range map[string]struct {
		got  any
		want bool
	}{
		"the same":            {recorded, true},
		"one rule fewer":      {recorded[:1], true},
		"one name fewer":      {[]any{names("sqs")}, true},
		"one port fewer":      {[]any{map[string]any{"ports": []any{"6379"}}}, true},
		"another name":        {[]any{names("s3", "bedrock-runtime")}, false},
		"another port":        {[]any{map[string]any{"ports": []any{"443"}}}, false},
		"no port":             {[]any{map[string]any{}}, false},
		"an empty port list":  {[]any{map[string]any{"ports": []any{}}}, false},
		"no peer":             {[]any{map[string]any{"ports": []any{"443"}}}, false},
		"no rule":             {[]any{}, false},
		"a field of its own":  {[]any{map[string]any{"ports": []any{"6379"}, "to": []any{}}}, false},
		"a rule beside those": {append(slices.Clone(recorded), names("bedrock-runtime")), false},
	} {
		if got := opensNoMore(tc.got, recorded); got != tc.want {
			t.Errorf("%s: opensNoMore = %v, want %v", name, got, tc.want)
		}
	}
}
