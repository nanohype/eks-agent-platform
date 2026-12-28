package controller

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	agentsv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/agents/v1alpha1"
	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
)

func platformWith(kinds ...platformv1alpha1.DatastoreKind) *platformv1alpha1.Platform {
	p := &platformv1alpha1.Platform{ObjectMeta: metav1.ObjectMeta{Name: "t", Namespace: "tenants-t"}}
	for i, k := range kinds {
		p.Spec.Datastores = append(p.Spec.Datastores, platformv1alpha1.DatastoreSpec{
			Name: string(rune('a' + i)), Kind: k,
		})
	}
	return p
}

// The ports come from the declaration, and only for kinds that speak their own
// protocol.
//
// This is the bug that cost a live install: a tenant declared relational + cache,
// the substrate built Aurora and ElastiCache, the operator granted IAM to reach
// them — and default-deny egress dropped every packet, because the boundary was
// built from a constant instead of from spec.datastores. The Platform was Ready,
// the datastore was available, the credential was valid, and the connection timed
// out.
func TestDatastoreEgressPorts_DerivedFromTheDeclaration(t *testing.T) {
	for _, tc := range []struct {
		name  string
		kinds []platformv1alpha1.DatastoreKind
		want  []int
	}{
		{"relational", []platformv1alpha1.DatastoreKind{platformv1alpha1.DatastoreRelational}, []int{5432}},
		{"cache", []platformv1alpha1.DatastoreKind{platformv1alpha1.DatastoreCache}, []int{6379}},
		{"stream", []platformv1alpha1.DatastoreKind{platformv1alpha1.DatastoreStream}, []int{9098}},
		{"relational+cache", []platformv1alpha1.DatastoreKind{platformv1alpha1.DatastoreRelational, platformv1alpha1.DatastoreCache}, []int{5432, 6379}},
		// Two relational stores are one port, not two rules.
		{"two relational", []platformv1alpha1.DatastoreKind{platformv1alpha1.DatastoreRelational, platformv1alpha1.DatastoreRelational}, []int{5432}},
		// The 443 kinds are deliberately absent — see datastoreEgressPorts.
		{"objectStore", []platformv1alpha1.DatastoreKind{platformv1alpha1.DatastoreObjectStore}, []int{}},
		{"keyValue", []platformv1alpha1.DatastoreKind{platformv1alpha1.DatastoreKeyValue}, []int{}},
		{"queue", []platformv1alpha1.DatastoreKind{platformv1alpha1.DatastoreQueue}, []int{}},
		{"none", nil, []int{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := datastoreEgressPorts(platformWith(tc.kinds...))
			if len(got) != len(tc.want) {
				t.Fatalf("ports = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("ports = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// A tenant that declares no datastore must gain no egress it did not have.
//
// The fix opens ports, so the thing to prove is that it opens them for exactly
// the tenants that asked. A rule that appears unconditionally would widen every
// tenant's boundary on the way to fixing one.
func TestTenantEgressCiliumRules_NoDatastoreNoNewRule(t *testing.T) {
	base := tenantEgressCiliumRules(nil, nil)
	withPG := tenantEgressCiliumRules([]int{5432}, nil)

	if len(withPG) != len(base)+1 {
		t.Fatalf("declaring a datastore should add exactly one rule: base=%d with=%d", len(base), len(withPG))
	}
	for _, raw := range base {
		rule := raw.(map[string]interface{})
		ents, _ := rule["toEntities"].([]interface{})
		for _, e := range ents {
			if e == "all" {
				t.Fatal("the base tenant allow-list must not reach `all` — that is the gateway's " +
					"privilege and the reason application pods cannot call Bedrock directly")
			}
		}
	}
}

// And the rule it does add carries the declared ports, as TCP, to `all`.
func TestTenantEgressCiliumRules_DatastoreRuleShape(t *testing.T) {
	rules := tenantEgressCiliumRules([]int{5432, 6379}, nil)
	last := rules[len(rules)-1].(map[string]interface{})

	ents := last["toEntities"].([]interface{})
	if len(ents) != 1 || ents[0] != "all" {
		t.Fatalf("toEntities = %v, want [all]", ents)
	}
	ports := last["toPorts"].([]interface{})[0].(map[string]interface{})["ports"].([]interface{})
	if len(ports) != 2 {
		t.Fatalf("want 2 ports, got %v", ports)
	}
	for i, want := range []string{"5432", "6379"} {
		p := ports[i].(map[string]interface{})
		if p["port"] != want || p["protocol"] != "TCP" {
			t.Errorf("port[%d] = %v, want %s/TCP", i, p, want)
		}
	}
}

// The 443 kinds are bounded by hostname, and the hostname is the whole point.
//
// Bedrock answers on 443 from an in-VPC PrivateLink address, so neither a port
// nor a CIDR separates it from S3. Only the name does. A rule that widened to
// *.amazonaws.com — or to a bare 443 — would hand every application pod a direct
// route to the model plane and reduce the gateway to a convention.
func TestAWSServiceFQDNs_NameTheServiceNotTheWildcard(t *testing.T) {
	got := awsServiceFQDNs(platformWith(
		platformv1alpha1.DatastoreObjectStore,
		platformv1alpha1.DatastoreKeyValue,
		platformv1alpha1.DatastoreQueue,
	), "us-west-2")

	want := []string{
		"s3.us-west-2.amazonaws.com",
		"*.s3.us-west-2.amazonaws.com",
		"dynamodb.us-west-2.amazonaws.com",
		"sqs.us-west-2.amazonaws.com",
	}
	if len(got) != len(want) {
		t.Fatalf("fqdns = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("fqdns = %v, want %v", got, want)
		}
	}
	for _, n := range got {
		if strings.Contains(n, "*") && n != "*.s3.us-west-2.amazonaws.com" {
			t.Errorf("%q is a pattern; a wildcard over amazonaws.com matches "+
				"bedrock-runtime and gives away the model boundary", n)
		}
		if strings.Contains(n, "bedrock") {
			t.Errorf("%q reaches the model plane directly, which is the gateway's job alone", n)
		}
	}
}

// The rule follows the grant. A Platform whose tenant role may read a secret
// reaches Secrets Manager, once however many grants it holds, and one whose role
// may read none does not.
func TestAWSServiceFQDNs_SecretsManagerFollowsTheGrant(t *testing.T) {
	const host = "secretsmanager.us-west-2.amazonaws.com"
	reads := func(p *platformv1alpha1.Platform) *platformv1alpha1.Platform {
		p.Spec.Identity.DirectSecretReads = []string{"vendor/key", "oncall/hmac"}
		return p
	}
	oneRead := platformWith()
	oneRead.Spec.Identity.DirectSecretReads = []string{"vendor/key"}
	for _, tc := range []struct {
		name string
		p    *platformv1alpha1.Platform
		want []string
	}{
		{"one declared read", oneRead, []string{host}},
		{"declared reads", reads(platformWith()), []string{host}},
		{"relational, for its master secret", platformWith(platformv1alpha1.DatastoreRelational), []string{host}},
		{"both", reads(platformWith(platformv1alpha1.DatastoreRelational)), []string{host}},
		{"beside a queue", reads(platformWith(platformv1alpha1.DatastoreQueue)), []string{"sqs.us-west-2.amazonaws.com", host}},
		{"neither", platformWith(platformv1alpha1.DatastoreQueue), []string{"sqs.us-west-2.amazonaws.com"}},
		{"nothing declared", platformWith(), []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := awsServiceFQDNs(tc.p, "us-west-2"); !slices.Equal(got, tc.want) {
				t.Fatalf("fqdns = %v, want %v", got, tc.want)
			}
		})
	}
	if got := awsServiceFQDNs(reads(platformWith()), ""); got != nil {
		t.Fatalf("an unknown region must yield no rule, got %v", got)
	}
}

// A capability opens the API its grant is for, and only that one. Every
// capability in the vocabulary needs a hostname, so one added without it fails
// here instead of timing out in a tenant's pod.
func TestAWSServiceFQDNs_CapabilitiesFollowTheGrant(t *testing.T) {
	hosts := map[platformv1alpha1.Capability]string{
		platformv1alpha1.CapabilitySES:                  "email.us-west-2.amazonaws.com",
		platformv1alpha1.CapabilityEventBridgeScheduler: "scheduler.us-west-2.amazonaws.com",
	}
	if len(hosts) != len(capabilityGrantSids) {
		t.Fatalf("%d capabilities are granted and %d have a hostname here", len(capabilityGrantSids), len(hosts))
	}
	for c := range capabilityGrantSids {
		t.Run(string(c), func(t *testing.T) {
			p := platformWith()
			p.Spec.Identity.Capabilities = []platformv1alpha1.Capability{c}
			if got := awsServiceFQDNs(p, "us-west-2"); !slices.Equal(got, []string{hosts[c]}) {
				t.Fatalf("fqdns = %v, want [%s]", got, hosts[c])
			}
			if got := awsServiceFQDNs(p, ""); got != nil {
				t.Fatalf("an unknown region must yield no rule, got %v", got)
			}
		})
	}
}

// One name is enough to open the rule, so a Platform that declares a single need
// is not left with none, and it opens TCP 443 on that name and no other port.
func TestTenantEgressCiliumRules_OneHostOpensTheRule(t *testing.T) {
	const host = "sqs.us-west-2.amazonaws.com"
	rules := tenantEgressCiliumRules(nil, []string{host})
	if want := len(tenantEgressCiliumRules(nil, nil)) + 1; len(rules) != want {
		t.Fatalf("one name gives %d rules, want %d", len(rules), want)
	}
	want := map[string]interface{}{
		"toFQDNs": []interface{}{map[string]interface{}{"matchName": host}},
		"toPorts": ciliumPorts("443/TCP"),
	}
	if got := rules[len(rules)-1]; !reflect.DeepEqual(got, want) {
		t.Fatalf("the rule it opens is %v, want %v", got, want)
	}
}

// The bucket form is a matchPattern and every other name a matchName. As a
// matchName the bucket form would compare the asterisk literally and match no
// host, while the policy still reported Valid.
func TestTenantEgressCiliumRules_BucketHostsArePatterns(t *testing.T) {
	rules := tenantEgressCiliumRules(nil, awsServiceFQDNs(platformWith(
		platformv1alpha1.DatastoreObjectStore, platformv1alpha1.DatastoreQueue), "us-west-2"))
	last := rules[len(rules)-1].(map[string]interface{})
	want := []interface{}{
		map[string]interface{}{"matchName": "s3.us-west-2.amazonaws.com"},
		map[string]interface{}{"matchPattern": "*.s3.us-west-2.amazonaws.com"},
		map[string]interface{}{"matchName": "sqs.us-west-2.amazonaws.com"},
	}
	if got := last["toFQDNs"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("toFQDNs = %v, want %v", got, want)
	}
}

// The protocol kinds are reached on their own port, and the AWS kinds contribute
// no port. The two halves must not leak into each other.
func TestAWSServiceFQDNs_ProtocolKindsContributeNoHostname(t *testing.T) {
	if got := awsServiceFQDNs(platformWith(
		platformv1alpha1.DatastoreCache,
		platformv1alpha1.DatastoreStream,
	), "us-west-2"); len(got) != 0 {
		t.Errorf("cache/stream need no AWS endpoint, got %v", got)
	}
	if got := datastoreEgressPorts(platformWith(
		platformv1alpha1.DatastoreObjectStore,
		platformv1alpha1.DatastoreKeyValue,
		platformv1alpha1.DatastoreQueue,
	)); len(got) != 0 {
		t.Errorf("objectStore/keyValue/queue are bounded by hostname, not port, got %v", got)
	}
}

// An unknown region fails CLOSED.
//
// The alternative to a named endpoint is a bare 443, and that is precisely the
// boundary this design refuses. A tenant reaching nothing is a visible outage; a
// tenant reaching everything on 443 is a silent hole.
func TestAWSServiceFQDNs_UnknownRegionFailsClosed(t *testing.T) {
	p := platformWith(platformv1alpha1.DatastoreObjectStore)
	if got := awsServiceFQDNs(p, ""); got != nil {
		t.Fatalf("an unknown region must yield no rule, got %v", got)
	}

	// Neither policy that names a service stands a region of its own in for the one
	// it was not given.
	cl := ciliumTestClient(t)
	fleet := &agentsv1alpha1.AgentFleet{ObjectMeta: metav1.ObjectMeta{Name: "workers", Namespace: PlatformNamespace(p)}}
	if err := (&PlatformReconciler{Client: cl, NetworkEngine: NetworkEngineCilium}).ensureTenantCiliumEgress(context.Background(), p); err != nil {
		t.Fatalf("ensureTenantCiliumEgress: %v", err)
	}
	if err := (&AgentFleetReconciler{Client: cl, NetworkEngine: NetworkEngineCilium}).ensureFleetCiliumEgress(context.Background(), fleet, p); err != nil {
		t.Fatalf("ensureFleetCiliumEgress: %v", err)
	}
	for _, name := range []string{"tenant-egress", "fleet-workers"} {
		egress, _, _ := unstructured.NestedSlice(getCNP(t, cl, PlatformNamespace(p), name).Object, "spec", "egress")
		if len(egress) == 0 {
			t.Fatalf("%s carries no egress rule; the check would pass vacuously", name)
		}
		for _, rule := range egress {
			if names := asObject(t, rule, name)["toFQDNs"]; names != nil {
				t.Errorf("with no region, %s opens %v", name, names)
			}
		}
	}
}

// toFQDNs is inert unless cilium can observe the tenant's DNS answers, so the
// DNS rule has to carry an L7 matchPattern. Without it the policy is accepted,
// reports Valid, and silently denies every packet — which is the failure mode
// this whole file exists to stop repeating. The rule reaches the host's resolver
// alone, on the DNS port alone.
func TestTenantEgressCiliumRules_DNSRuleEnablesFQDNVisibility(t *testing.T) {
	want := map[string]interface{}{
		"toEndpoints": []interface{}{map[string]interface{}{"matchLabels": map[string]interface{}{
			"k8s:io.kubernetes.pod.namespace": "kube-system",
			"k8s:k8s-app":                     "kube-dns",
		}}},
		"toPorts": []interface{}{map[string]interface{}{
			"ports": []interface{}{
				map[string]interface{}{"port": "53", "protocol": "UDP"},
				map[string]interface{}{"port": "53", "protocol": "TCP"},
			},
			"rules": map[string]interface{}{"dns": []interface{}{map[string]interface{}{"matchPattern": "*"}}},
		}},
	}
	rules := tenantEgressCiliumRules(nil, []string{"s3.us-west-2.amazonaws.com"})
	if !slices.ContainsFunc(rules, func(rule interface{}) bool { return reflect.DeepEqual(rule, want) }) {
		t.Fatalf("no rule is %v — without its L7 dns matchPattern cilium cannot populate its FQDN cache, "+
			"so every toFQDNs rule matches nothing and silently denies: %v", want, rules)
	}
}
