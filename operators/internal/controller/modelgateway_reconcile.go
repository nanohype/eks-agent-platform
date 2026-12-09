/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	agentsv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/agents/v1alpha1"
	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
)

// modelGatewayFinalizer is set on every ModelGateway so we can reap the data
// plane's Gateway/EnvoyProxy/AIGatewayRoute/AIServiceBackend/Backend/policy
// resources before the CR is deleted. Without it, rapid Create→Delete would
// leave orphans — and an orphaned Gateway keeps an Envoy Deployment running.
const modelGatewayFinalizer = "agents.nanohype.dev/modelgateway-finalizer"

// The GroupVersions the operator generates into. A ModelGateway becomes a
// Gateway-API Gateway backed by an Envoy AI Gateway AIGatewayRoute, one
// AIServiceBackend per route, and a single Bedrock Backend. Lazy detect at
// reconcile time — clusters without Envoy AI Gateway / Gateway-API installed
// see a NoKindMatch and the reconciler surfaces phase=Pending, not an error.
var (
	aiGatewayGV = schema.GroupVersion{Group: "aigateway.envoyproxy.io", Version: "v1beta1"}
	// envoyGatewayGV carries Envoy Gateway's own extensions: EnvoyProxy (data
	// plane shape), Backend (upstream address), ClientTrafficPolicy (buffer
	// limits) and BackendTrafficPolicy (rate limits).
	envoyGatewayGV = schema.GroupVersion{Group: "gateway.envoyproxy.io", Version: "v1alpha1"}
	// Gateway API v1 serves Gateway and BackendTLSPolicy alike. BackendTLSPolicy
	// graduated to v1 in the standard channel; its older v1alpha3 is present in
	// the CRD but `served: false`, so emitting that version would be rejected at
	// apply time even though the kind exists.
	gatewayAPIGV = schema.GroupVersion{Group: "gateway.networking.k8s.io", Version: "v1"}
)

// gatewayClassName is the GatewayClass the Envoy AI Gateway install provides.
const gatewayClassName = "envoy-ai-gateway"

// gatewayListenerPort is the HTTP listener port on the per-Platform Gateway.
// Envoy Gateway provisions a data-plane Service exposing it; tenant workloads
// point their model client's base URL at it.
const gatewayListenerPort = 8080

// bedrockAnthropicVersion is the Anthropic API version Bedrock speaks. The
// AIServiceBackend carries it so the gateway stamps it on translated requests;
// it is Bedrock's own constant, not a model or SDK version.
const bedrockAnthropicVersion = "bedrock-2023-05-31"

// bedrockHTTPSPort is the port the Bedrock Backend dials, and the same number
// gatewayEgressCiliumRules binds for the gateway's Envoy pods — where the
// comment notes that the port bound plus the pod selector *is* the model
// boundary, since PrivateLink makes FQDN matching depend on cilium's DNS proxy.
// The two are separate documents that must agree: dial a port egress does not
// allow and the gateway hangs until the connection times out, which surfaces as
// a slow model call rather than as a misconfiguration. Named here, and the
// agreement asserted in TestModelGatewayBedrockBackendEndpoint.
const bedrockHTTPSPort = 443

// clientBufferLimit raises Envoy's request buffer from its 32KiB default.
// Upstream calls this out directly: the default "is not sufficient for AI
// workloads". A long prompt exceeds it, so leaving it unset fails on real
// traffic while passing every smoke test.
const clientBufferLimit = "50Mi"

// Bedrock's InvokeModel takes a guardrail through request headers, and
// Converse takes it in the request body's guardrailConfig and does not read the
// headers. The gateway sets whichever the route's upstream call reads, and
// `set` overwrites what the client sent there, so the caller cannot name
// another guardrail or none. An InvokeModel body can also carry
// amazon-bedrock-guardrailConfig, which tags the input the guardrail evaluates
// and chooses how a stream is processed, so on every guarded anthropic-family
// route the gateway removes the caller's: its first copy, since v1.3.0 removes
// one match per name, as SECURITY.md records.
// A Converse body can narrow the guardrail too, through guardContent blocks
// inside its messages, which the gateway cannot reach; SECURITY.md says how.
//
//	https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_InvokeModel.html
//	https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html
const (
	guardrailIDHeader          = "X-Amzn-Bedrock-GuardrailIdentifier"
	guardrailVersionHeader     = "X-Amzn-Bedrock-GuardrailVersion"
	converseGuardrailField     = "guardrailConfig"
	invokeGuardrailConfigField = "amazon-bedrock-guardrailConfig"
)

// aiGatewayModelHeader is the header Envoy AI Gateway derives from the request
// body's model id, and the only thing tying a route's match rule to that same
// route's rate limit. Both are built here, in separate literals, and nothing in
// Go compares them: the match rule selects the backend, the BackendTrafficPolicy
// clientSelector decides which requests the limit counts. Spelled differently in
// one of the two places, routing still works and the limit silently matches zero
// requests — a tenant's declared rpm cap becomes no cap at all, with the CR still
// reporting Ready. One name, used twice, is what makes that undrifted.
const aiGatewayModelHeader = "x-ai-eg-model"

// resolvePlatform fetches the Platform a ModelGateway references and
// returns the resolved tenant namespace + readiness. Returns nil platform
// + ErrPlatformNotFound when the ref is dangling so the reconciler can
// surface that as a status condition rather than retrying forever.
var errPlatformNotFound = errors.New("platformRef not found")

// getReferencedPlatform fetches the Platform named by a same-namespace
// Spec.PlatformRef. It is the one implementation shared by every workload
// reconciler's resolve*Platform helper. A missing Platform maps to notFound so
// each caller keeps its own sentinel — the budget reconciler treats a dangling
// ref as Pending (re-driven by Platform create events), the agent workloads
// surface it as a status condition — while any other Get error is wrapped
// uniformly.
func getReferencedPlatform(ctx context.Context, c client.Client, namespace, refName string, notFound error) (*platformv1alpha1.Platform, error) {
	var p platformv1alpha1.Platform
	key := types.NamespacedName{Namespace: namespace, Name: refName}
	if err := c.Get(ctx, key, &p); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, notFound
		}
		return nil, fmt.Errorf("get platform %s: %w", key, err)
	}
	return &p, nil
}

func (r *ModelGatewayReconciler) resolvePlatform(ctx context.Context, mg *agentsv1alpha1.ModelGateway) (*platformv1alpha1.Platform, error) {
	return getReferencedPlatform(ctx, r.Client, mg.Namespace, mg.Spec.PlatformRef.Name, errPlatformNotFound)
}

// modelFamilyAnthropic is the one family whose own wire format the gateway
// serves directly. Both the upstream schema and the client-facing contract
// branch on it, for related but distinct reasons — see backendSchemaFor and
// effectiveRouteAPI.
const modelFamilyAnthropic = "anthropic"

// backendSchemaFor maps a route to the Envoy AI Gateway upstream schema that
// serves it.
//
// AWSAnthropic accepts native Anthropic Messages on /v1/messages and OpenAI
// chat completions on /v1/chat/completions, translating either to Bedrock —
// so an Anthropic-family route keeps the model's own wire shape end to end,
// with thinking blocks, cache points and tool use intact.
//
// Everything else — the other foundation families and imported open-weight
// models — goes through AWSBedrock, which translates OpenAI-shaped requests to
// Bedrock's Converse API.
func backendSchemaFor(route agentsv1alpha1.ModelRouteSpec) string {
	if route.ModelSource != agentsv1alpha1.ModelSourceImported && route.ModelFamily == modelFamilyAnthropic {
		return schemaAWSAnthropic
	}
	return schemaAWSBedrock
}

// The Envoy AI Gateway upstream schemas backendSchemaFor chooses between.
// AWSAnthropic sends every call as InvokeModel. AWSBedrock sends chat
// completions as Converse and embeddings as Titan's InvokeModel.
const (
	schemaAWSAnthropic = "AWSAnthropic"
	schemaAWSBedrock   = "AWSBedrock"
)

// endpoint prefixes the gateway serves each client-facing wire format under.
//
// These are Envoy AI Gateway's own defaults, not a choice made here: the
// extproc registers a body-parsing processor per endpoint path, so a request
// to an unregistered path never gets the model name extracted from its body,
// never receives the x-ai-eg-model header, and matches no route rule. The
// caller sees a routing failure from a gateway that reports healthy, which is
// why the base URL is published rather than left for callers to assemble.
const (
	anthropicAPIPrefix = "/anthropic"
	openAIAPIPrefix    = "/v1"
)

// effectiveRouteAPI resolves the wire format callers speak to a route.
//
// An explicit spec.api wins; the CRD already rejects Anthropic on anything but
// an anthropic-family foundation route, so a set value is known to be
// serveable. Unset, it follows the model: only the Anthropic family is
// reachable in its native shape, so everything else resolves to OpenAI.
//
// This deliberately mirrors backendSchemaFor rather than reusing it. They
// answer different questions — one picks the upstream translator, the other
// the client-facing contract — and an anthropic-family route can legitimately
// be served as OpenAI while still using the AWSAnthropic backend.
func effectiveRouteAPI(route agentsv1alpha1.ModelRouteSpec) agentsv1alpha1.RouteAPI {
	if route.API != "" {
		return route.API
	}
	if route.ModelSource != agentsv1alpha1.ModelSourceImported && route.ModelFamily == modelFamilyAnthropic {
		return agentsv1alpha1.RouteAPIAnthropic
	}
	return agentsv1alpha1.RouteAPIOpenAI
}

// RouteBaseURL is the base URL a client of the given wire format is configured
// with — the gateway endpoint plus the prefix that format is served under.
//
// Exported alongside ModelGatewayEndpoint because the endpoint alone is not a
// usable base for any client, and every caller that has assembled one by hand
// has had to know a prefix the platform is in a position to tell it.
func RouteBaseURL(platform *platformv1alpha1.Platform, api agentsv1alpha1.RouteAPI) string {
	prefix := openAIAPIPrefix
	if api == agentsv1alpha1.RouteAPIAnthropic {
		prefix = anthropicAPIPrefix
	}
	return ModelGatewayEndpoint(platform) + prefix
}

// routeStatuses is the published per-route client contract.
func routeStatuses(mg *agentsv1alpha1.ModelGateway, platform *platformv1alpha1.Platform) []agentsv1alpha1.RouteStatus {
	out := make([]agentsv1alpha1.RouteStatus, 0, len(mg.Spec.Routes))
	for _, route := range mg.Spec.Routes {
		api := effectiveRouteAPI(route)
		out = append(out, agentsv1alpha1.RouteStatus{
			Name:    route.Name,
			API:     api,
			BaseURL: RouteBaseURL(platform, api),
		})
	}
	return out
}

// Failures a caller of publishedRoutes has to tell apart. The first two are
// timing — a gateway that has not reconciled yet resolves itself — and the
// third is a spec error that never will.
var (
	errGatewayNotFound     = errors.New("no ModelGateway references this Platform")
	errGatewayNotPublished = errors.New("ModelGateway has not published its route contract yet")
	errGatewayAmbiguous    = errors.New("more than one ModelGateway references this Platform")
)

// publishedRoutes reads a Platform's route contract off ModelGateway status,
// keyed by route name.
//
// Callers configure a model client from this rather than from
// ModelGatewayEndpoint, because the endpoint alone is not a usable base URL for
// any client — the gateway serves each wire format under its own prefix, and a
// request to an unprefixed path reaches no body processor, gets no
// x-ai-eg-model header, and matches no route rule. That failure looks like a
// healthy gateway with a dead data path, which is why the base URL is read from
// what the reconciler published rather than assembled by each caller.
//
// Ambiguity is an error, not a choice. Every rendered object is named from the
// Platform (see namesFor), so two ModelGateways referencing one Platform are
// two writers of one Gateway; picking either would report a contract the tenant
// may not be getting.
func publishedRoutes(ctx context.Context, c client.Client, platform *platformv1alpha1.Platform) (map[string]agentsv1alpha1.RouteStatus, error) {
	var list agentsv1alpha1.ModelGatewayList
	if err := c.List(ctx, &list, client.InNamespace(platform.Namespace)); err != nil {
		return nil, fmt.Errorf("list ModelGateways: %w", err)
	}
	var found *agentsv1alpha1.ModelGateway
	for i := range list.Items {
		if list.Items[i].Spec.PlatformRef.Name != platform.Name {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("%w: %s and %s", errGatewayAmbiguous, found.Name, list.Items[i].Name)
		}
		found = &list.Items[i]
	}
	if found == nil {
		return nil, errGatewayNotFound
	}
	if len(found.Status.Routes) == 0 {
		return nil, fmt.Errorf("%w: %s", errGatewayNotPublished, found.Name)
	}
	out := make(map[string]agentsv1alpha1.RouteStatus, len(found.Status.Routes))
	for _, route := range found.Status.Routes {
		out[route.Name] = route
	}
	return out, nil
}

// routeNames lists the published route names in sorted order, for an error
// message that tells the reader what they could have asked for.
func routeNames(routes map[string]agentsv1alpha1.RouteStatus) []string {
	names := make([]string, 0, len(routes))
	for name := range routes {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// effectiveModelID is the identifier the gateway sends upstream: an imported
// route's model ARN, or a foundation route's cross-region inference profile
// when set, else its bare model id.
func effectiveModelID(route agentsv1alpha1.ModelRouteSpec) string {
	if route.ModelSource != agentsv1alpha1.ModelSourceImported && route.CrossRegionProfile != "" {
		return route.CrossRegionProfile
	}
	return route.ModelID
}

// guardrail is a Bedrock guardrail as a model call names it: an identifier (an
// id or an ARN) and a version.
type guardrail struct {
	id      string
	version string
}

// refGuardrail is the guardrail a GuardrailRef names. The CRD holds its version
// to a number, so a ref always names a numbered version and never the draft.
func refGuardrail(ref *agentsv1alpha1.GuardrailRef) guardrail {
	return guardrail{id: ref.Name, version: strconv.FormatInt(int64(ref.Version), 10)}
}

// baselineRereadInterval is how long passes serve the baseline guardrail last
// read before one reads it from SSM again. The first pass after the interval
// makes the read, and each gateway takes what it read on its first pass after
// the read completes. A Ready gateway passes every readyRecheckInterval, so a
// new version that landing-zone publishes, or a baseline published after the
// operator started, reaches it within about this plus two of those, with no
// restart. It costs one read of each key per interval, however many gateways
// the cluster runs.
const baselineRereadInterval = 5 * time.Minute

// baselineReadTimeout bounds one read of the baseline guardrail. A read that
// hangs then holds up only the pass that made it, and ends before the next
// read is due, so two reads never race to store their answers.
const baselineReadTimeout = 30 * time.Second

// baseline is the cluster's baseline guardrail for this pass: the one
// resolveGuardrail falls back to for a route that names none and whose gateway
// sets no default.
//
// The first pass reads it from SSM, because the value read at startup can be
// old by then: a replica that waited for the leader lease read it when it
// started. After that, the first pass to find baselineRereadInterval gone since
// the last read reads it again, and the passes that run meanwhile serve the
// value they find.
//
// The baseline fails closed. Once it is one a route can carry (applicable), a
// read that finds none keeps it: the keys gone or empty, an id with no version,
// or a version that is not a number. So no read takes an applied guardrail off
// the routes, and withdrawing it on purpose takes an operator restart, which
// starts from what SSM holds, as startup does. Before an applicable baseline
// is held, a read takes what SSM holds, and GuardrailUnenforced names each
// route that carries none.
//
// A read that keeps the value read last is logged and counted on
// agents_baseline_guardrail_unreadable_total: reason not_applicable when SSM
// holds no applicable baseline, read_failed when the read itself fails. A
// failed read does not fail the gateway's pass, and the next read is an
// interval later. A read cut short because the pass's own context ended, as it
// does when the operator stops, is neither logged nor counted.
func (r *ModelGatewayReconciler) baseline(ctx context.Context) guardrail {
	r.baselineMu.Lock()
	last := guardrail{id: r.GuardrailID, version: r.GuardrailVersion}
	now := r.now()
	due := r.ResolveBaseline != nil && !now.Before(r.baselineDue)
	if due {
		r.baselineDue = now.Add(baselineRereadInterval)
	}
	r.baselineMu.Unlock()
	if !due {
		return last
	}

	readCtx, cancel := context.WithTimeout(ctx, baselineReadTimeout)
	defer cancel()
	id, version, err := r.ResolveBaseline(readCtx)
	logger := log.FromContext(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return last
		}
		baselineGuardrailUnreadableTotal.WithLabelValues(baselineReadFailed).Inc()
		logger.Error(err, "could not read the cluster's baseline guardrail; routes keep the one read last",
			"guardrailID", last.id, "guardrailVersion", last.version, "retryAfter", baselineRereadInterval)
		return last
	}
	read := guardrail{id: id, version: version}
	if last.applicable() && !read.applicable() {
		baselineGuardrailUnreadableTotal.WithLabelValues(baselineNotApplicable).Inc()
		logger.Error(errBaselineNotApplicable, "the cluster's baseline guardrail in SSM is not one a route can carry; routes keep the one read last",
			"foundGuardrailID", read.id, "foundGuardrailVersion", read.version,
			"guardrailID", last.id, "guardrailVersion", last.version)
		return last
	}
	r.baselineMu.Lock()
	r.GuardrailID, r.GuardrailVersion = read.id, read.version
	r.baselineMu.Unlock()
	if read != last {
		logger.Info("the cluster's baseline guardrail changed; each gateway takes it on its next pass",
			"guardrailID", read.id, "guardrailVersion", read.version,
			"previousGuardrailID", last.id, "previousGuardrailVersion", last.version)
	}
	return read
}

// The reasons agents_baseline_guardrail_unreadable_total counts a read under.
const (
	// baselineReadFailed: the read itself failed.
	baselineReadFailed = "read_failed"
	// baselineNotApplicable: SSM answered with no baseline a route can carry,
	// while the reconciler held one that can.
	baselineNotApplicable = "not_applicable"
)

// baselineUnreadableReasons is every reason above. Each exports zero from
// startup (newBaselineGuardrailUnreadableTotal), so a reason added here is one
// an alert sees from its first event.
var baselineUnreadableReasons = []string{baselineReadFailed, baselineNotApplicable}

// errBaselineNotApplicable is what a read that kept the baseline because SSM
// holds none a route can carry logs as its error.
var errBaselineNotApplicable = errors.New("SSM holds no guardrail id with a numbered version")

// applicable reports whether a route that falls back to g carries it: g has an
// id and a numbered version. resolveGuardrail applies no other.
func (g guardrail) applicable() bool {
	return g.id != "" && numberedVersion.MatchString(g.version)
}

// now is the current time as Clock reads it.
func (r *ModelGatewayReconciler) now() time.Time {
	if r.Clock == nil {
		return clock.RealClock{}.Now()
	}
	return r.Clock.Now()
}

// numberedVersion matches a guardrail version Bedrock numbers, the same range
// the CRD holds a ref's version to. Anything else is the guardrail's working
// draft, which changes every time the guardrail is edited, or no version at all.
var numberedVersion = regexp.MustCompile(`^[1-9][0-9]{0,7}$`)

// resolveGuardrail picks the guardrail for a route: the route's own ref wins,
// then the gateway default, then the cluster baseline resolved from SSM, and
// the route applies the first of the three that is set. The gap is gapNone
// when that guardrail can be applied, gapNoGuardrail when none of the three is
// set, and gapUnversioned when the one that is set names no numbered version:
// the cluster baseline published as its draft, or a ref stored without a
// version. That one is not applied, and the route does not fall back to
// another in its place.
func resolveGuardrail(mg *agentsv1alpha1.ModelGateway, route agentsv1alpha1.ModelRouteSpec, baseline guardrail) (guardrail, guardrailGap) {
	var g guardrail
	switch {
	case route.GuardrailRef != nil:
		g = refGuardrail(route.GuardrailRef)
	case mg.Spec.DefaultGuardrailRef != nil:
		g = refGuardrail(mg.Spec.DefaultGuardrailRef)
	case baseline.id != "":
		g = baseline
	default:
		return guardrail{}, gapNoGuardrail
	}
	if !numberedVersion.MatchString(g.version) {
		return guardrail{}, gapUnversioned
	}
	return g, gapNone
}

// guardrailGap is why a route is served without a guardrail on every call.
type guardrailGap int

const (
	// gapNone: the route carries a guardrail on every call.
	gapNone guardrailGap = iota
	// gapImportedModel: Bedrock applies an inline guardrail to foundation
	// models only, so an imported route carries none.
	gapImportedModel
	// gapNoGuardrail: the route names no guardrail, the gateway sets no
	// default, and the cluster publishes no baseline.
	gapNoGuardrail
	// gapUnversioned: the guardrail the route resolves to names no numbered
	// version, so it is not applied.
	gapUnversioned
	// gapEmbeddings: Bedrock applies no guardrail to an embedding model and
	// refuses a call that names one, so an embeddings route carries none.
	gapEmbeddings
	// gapEmbeddingModelAsChat: the route is left at task chat but calls an
	// embedding model, so it carries no guardrail, as an embeddings route does.
	// Declared task embeddings, it is reported as gapEmbeddings instead.
	gapEmbeddingModelAsChat
)

// guardrailGaps is the order the condition message lists the gaps in, with
// the wording for each.
var guardrailGaps = []struct {
	gap  guardrailGap
	text string
}{
	{gapImportedModel, "an imported model: Bedrock applies an inline guardrail to foundation models only, so enforcing one needs ApplyGuardrail"},
	{gapEmbeddings, "an embedding model: Bedrock applies no guardrail to one and refuses a call that names one, so enforcing one needs ApplyGuardrail"},
	{gapEmbeddingModelAsChat, "an embedding model left at task chat: Bedrock applies no guardrail to one and refuses a call that names one, so none is set, as for a route that declares task embeddings"},
	{gapNoGuardrail, "no guardrail resolved: no route or gateway guardrailRef, and no cluster baseline"},
	{gapUnversioned, "its guardrail names no numbered version (the cluster baseline published as its draft, or a ref stored without a version), so none is applied"},
}

// embeddingModel matches the foundation-model and inference-profile ids of
// Bedrock's embedding models in the families a route can name: Titan
// Embeddings, Nova multimodal embeddings and Cohere Embed.
var embeddingModel = regexp.MustCompile(`^([a-z-]+\.)?(amazon\.titan-embed-|amazon\.nova-[a-z0-9-]*embeddings|cohere\.embed-)`)

// isEmbeddingModel reports whether a foundation route calls one of Bedrock's
// embedding models. The model called is effectiveModelID's, the one the route
// rule names upstream: the inference profile when the route sets one, and its
// modelId otherwise. A profile given as an ARN may name an application
// inference profile, whose ARN names no model, so the route's modelId stands
// for the model then.
func isEmbeddingModel(route agentsv1alpha1.ModelRouteSpec) bool {
	called := effectiveModelID(route)
	if strings.HasPrefix(called, "arn:") {
		called = route.ModelID
	}
	return embeddingModel.MatchString(called)
}

// routeTask is what a route's model does. Unset reads as chat, the value the
// CRD defaults it to.
func routeTask(route agentsv1alpha1.ModelRouteSpec) agentsv1alpha1.RouteTask {
	if route.Task == "" {
		return agentsv1alpha1.RouteTaskChat
	}
	return route.Task
}

// guardrailHeaders is the headerMutation that applies g to an InvokeModel
// call.
func guardrailHeaders(g guardrail) map[string]any {
	return map[string]any{
		"set": []any{
			map[string]any{"name": guardrailIDHeader, "value": g.id},
			map[string]any{"name": guardrailVersionHeader, "value": g.version},
		},
	}
}

// invokeGuardrailConfigRemoved is the bodyMutation every guarded
// anthropic-family route carries, since its calls are all InvokeModel: it
// removes the caller's amazon-bedrock-guardrailConfig. Envoy AI Gateway v1.3.0
// deletes one match per name, so where a body repeats the key the first copy goes
// and the second stays. It applies a route's removals before its sets, to the
// body it translated for Bedrock or, when it translated none, to the caller's
// (internal/bodymutator/body_mutator.go, internal/extproc/processor_impl.go),
// and sends a body it fails to rewrite on unchanged, logging the failure
// (internal/extproc/util.go).
func invokeGuardrailConfigRemoved() map[string]any {
	return map[string]any{
		"remove": []any{invokeGuardrailConfigField},
	}
}

// converseGuardrail is the Converse request body's guardrailConfig.
type converseGuardrail struct {
	Identifier string `json:"guardrailIdentifier"`
	Version    string `json:"guardrailVersion"`
}

// guardrailBody is the bodyMutation that applies g to a Converse call. Envoy AI
// Gateway v1.3.0 applies a route's bodyMutation to the body it has already
// translated for Bedrock, before signing it (internal/extproc/processor_impl.go),
// and writes a value that parses as JSON as raw JSON (internal/bodymutator), so
// the value is guardrailConfig's object, encoded. The mutation reaches every
// request the route carries, its count_tokens and tokenize calls included,
// which go to Bedrock's CountTokens, whose request defines no guardrailConfig.
func guardrailBody(g guardrail) map[string]any {
	// Marshalling a struct of two strings cannot fail.
	value, _ := json.Marshal(converseGuardrail{Identifier: g.id, Version: g.version})
	return map[string]any{
		"set": []any{
			map[string]any{"path": converseGuardrailField, "value": string(value)},
		},
	}
}

// unguardedRoute names a route served without a guardrail on every call, and
// why.
type unguardedRoute struct {
	route string
	gap   guardrailGap
}

// routeFamilyLabel is the model-family label value for a route. An imported
// route has no model family, so it carries the source instead.
func routeFamilyLabel(route agentsv1alpha1.ModelRouteSpec) string {
	if route.ModelSource == agentsv1alpha1.ModelSourceImported {
		return string(agentsv1alpha1.ModelSourceImported)
	}
	return route.ModelFamily
}

// gatewayNames derives every generated resource name from the Platform name so
// they stay stable across reconciles and collide with nothing else in the
// tenant namespace.
type gatewayNames struct {
	namespace string
	gateway   string
	backend   string
	// serviceAccount is the ServiceAccount the Envoy proxy runs under. Envoy
	// Gateway creates and owns it; the operator only names it, so the Platform
	// reconciler can bind it to the tenant role (ensureGatewayPodIdentity).
	serviceAccount string
}

func namesFor(platform *platformv1alpha1.Platform) gatewayNames {
	name := platform.Name + "-gateway"
	return gatewayNames{
		namespace:      PlatformNamespace(platform),
		gateway:        name,
		backend:        platform.Name + "-bedrock",
		serviceAccount: gatewayServiceAccountName(platform),
	}
}

// gatewayServiceAccountName is the ServiceAccount a Platform's gateway Envoy
// runs under: the Gateway's own name, which is also what Envoy Gateway would
// pick unpinned in GatewayNamespace mode (the proxy infra takes the Gateway's
// name there). Pinned anyway, because the Platform reconciler binds a Pod
// Identity association to it ahead of the ServiceAccount existing, and that
// binding must not depend on another project's default.
func gatewayServiceAccountName(platform *platformv1alpha1.Platform) string {
	return platform.Name + "-gateway"
}

// ModelGatewayEndpoint is the in-cluster base URL for a Platform's gateway.
//
// It is derived rather than looked up so callers that need the address without
// reading ModelGateway status — the eval workflow, for one — cannot drift from
// what the reconciler publishes. The EnvoyProxy pins the Service name, so this
// stays true for as long as both come from here.
func ModelGatewayEndpoint(platform *platformv1alpha1.Platform) string {
	n := namesFor(platform)
	return fmt.Sprintf("http://%s.%s.svc.cluster.local:%d", n.gateway, n.namespace, gatewayListenerPort)
}

// ensureGatewayResources renders a ModelGateway into an Envoy AI Gateway data
// plane living in the tenant's own namespace, and returns the in-cluster
// endpoint tenant workloads target.
//
// The Envoy proxy runs under its own ServiceAccount, <platform>-gateway, which
// Envoy Gateway creates and the Platform reconciler binds to the tenant IAM role
// with a Pod Identity association (ensureGatewayPodIdentity). Two things
// follow: the gateway reaches Bedrock with no credential of its own, and
// Bedrock sees the tenant's role ARN on every invocation — so per-tenant cost
// attribution keeps working exactly as it did when the app called Bedrock
// directly.
//
// Idempotent (CreateOrUpdate keyed by stable Platform+route names).
func (r *ModelGatewayReconciler) ensureGatewayResources(ctx context.Context, mg *agentsv1alpha1.ModelGateway, platform *platformv1alpha1.Platform, baseline guardrail) (string, []unguardedRoute, error) {
	n := namesFor(platform)
	labels := gatewayLabels(platform.Name)

	// 1. EnvoyProxy — the data-plane shape. Two settings carry weight:
	//
	//    envoyServiceAccount names the proxy's ServiceAccount, the one the
	//    Platform reconciler bound to the tenant role. It is deliberately not
	//    tenant-runtime. In GatewayNamespace mode Envoy Gateway applies the
	//    proxy ServiceAccount first and, finding one it did not create (no
	//    app.kubernetes.io/managed-by: envoy-gateway and owning-gateway labels),
	//    skips the entire data plane — no Deployment, no Service — while the
	//    Gateway still applies cleanly. And an account it does own it manages:
	//    its labels, an owner reference to the Gateway, automount off, and
	//    deletion with the Gateway. tenant-runtime is every tenant pod's
	//    identity, so it cannot be handed over; the gateway gets its own.
	//
	//    envoyService forces ClusterIP and a deterministic name. The Service
	//    type defaults to LoadBalancer, so leaving it unset provisions an AWS
	//    load balancer per Platform — billed hourly, idle, for a gateway whose
	//    only consumers are in-cluster. The name pin is what keeps the endpoint
	//    below predictable rather than an Envoy-generated one.
	if err := r.ensureUnstructured(ctx, envoyGatewayGV, "EnvoyProxy", n.namespace, n.gateway, labels, map[string]any{
		"provider": map[string]any{
			"type": "Kubernetes",
			"kubernetes": map[string]any{
				"envoyServiceAccount": map[string]any{"name": n.serviceAccount},
				"envoyService": map[string]any{
					"name": n.gateway,
					"type": "ClusterIP",
				},
			},
		},
	}); err != nil {
		return "", nil, err
	}

	// 2. The Gateway itself, pointed at that EnvoyProxy.
	if err := r.ensureUnstructured(ctx, gatewayAPIGV, "Gateway", n.namespace, n.gateway, labels, map[string]any{
		"gatewayClassName": gatewayClassName,
		"listeners": []any{
			map[string]any{
				"name":     "http",
				"protocol": "HTTP",
				"port":     int64(gatewayListenerPort),
				// Same, not All. Every object this reconciler renders — the
				// Gateway, its AIGatewayRoute, the AIServiceBackends and the
				// Backend — is created in the tenant's own namespace, so Same
				// admits every route the platform legitimately serves.
				//
				// All would let a Route in any namespace on the cluster attach
				// here: Gateway API allows a cross-namespace parentRef, and
				// ReferenceGrant gates backendRefs, not attachment. Anything that
				// attached would be proxied by this tenant's Envoy, which holds
				// the tenant's IAM role — inheriting its Bedrock model scoping, its quota and its
				// cost attribution — while carrying neither the guardrail
				// headerMutation nor a rate-limit clientSelector that matches it.
				"allowedRoutes": map[string]any{
					"namespaces": map[string]any{"from": "Same"},
				},
			},
		},
		"infrastructure": map[string]any{
			"parametersRef": map[string]any{
				"group": envoyGatewayGV.Group,
				"kind":  "EnvoyProxy",
				"name":  n.gateway,
			},
		},
	}); err != nil {
		return "", nil, err
	}

	// 3. Raise the client buffer limit off its 32KiB default (see the const).
	if err := r.ensureUnstructured(ctx, envoyGatewayGV, "ClientTrafficPolicy", n.namespace, n.gateway+"-buffer", labels, map[string]any{
		"targetRefs": []any{gatewayTargetRef(n.gateway)},
		"connection": map[string]any{"bufferLimit": clientBufferLimit},
	}); err != nil {
		return "", nil, err
	}

	// 4. One Bedrock upstream for the whole gateway. Routes differ by model,
	//    not by endpoint, so they share it.
	bedrockHost := fmt.Sprintf("bedrock-runtime.%s.amazonaws.com", r.Region)
	if err := r.ensureUnstructured(ctx, envoyGatewayGV, "Backend", n.namespace, n.backend, labels, map[string]any{
		"endpoints": []any{
			map[string]any{
				"fqdn": map[string]any{"hostname": bedrockHost, "port": int64(bedrockHTTPSPort)},
			},
		},
	}); err != nil {
		return "", nil, err
	}
	if err := r.ensureUnstructured(ctx, gatewayAPIGV, "BackendTLSPolicy", n.namespace, n.backend+"-tls", labels, map[string]any{
		"targetRefs": []any{
			map[string]any{"group": envoyGatewayGV.Group, "kind": "Backend", "name": n.backend},
		},
		"validation": map[string]any{
			"wellKnownCACertificates": "System",
			"hostname":                bedrockHost,
		},
	}); err != nil {
		return "", nil, err
	}

	// 5. Per route: an AIServiceBackend carrying the upstream wire schema, and a
	//    BackendSecurityPolicy telling the gateway to sign for Bedrock. The
	//    policy names only a region — the AWS default credential chain resolves
	//    the Pod Identity association bound to the tenant ServiceAccount, so no
	//    static credential is stored anywhere.
	var unguarded []unguardedRoute
	rules := make([]any, 0, len(mg.Spec.Routes))
	rateLimitRules := make([]any, 0, len(mg.Spec.Routes))

	for _, route := range mg.Spec.Routes {
		routeName := platform.Name + "-" + route.Name
		routeLbls := routeLabels(platform.Name, routeFamilyLabel(route))

		if err := r.ensureUnstructured(ctx, aiGatewayGV, "AIServiceBackend", n.namespace, routeName, routeLbls, map[string]any{
			"schema": map[string]any{
				"name":    backendSchemaFor(route),
				"version": bedrockAnthropicVersion,
			},
			"backendRef": map[string]any{
				"group": envoyGatewayGV.Group,
				"kind":  "Backend",
				"name":  n.backend,
			},
		}); err != nil {
			return "", nil, err
		}

		if err := r.ensureUnstructured(ctx, aiGatewayGV, "BackendSecurityPolicy", n.namespace, routeName, routeLbls, map[string]any{
			"targetRefs": []any{
				map[string]any{"group": aiGatewayGV.Group, "kind": "AIServiceBackend", "name": routeName},
			},
			"type":           "AWSCredentials",
			"awsCredentials": map[string]any{"region": r.Region},
		}); err != nil {
			return "", nil, err
		}

		// The route rule. Callers select a route by its name — a stable alias
		// like "default" or "escalation" — and modelNameOverride swaps in the
		// real Bedrock identifier upstream. That keeps model ids inside this CR
		// instead of scattered through tenant application config.
		backendRef := map[string]any{
			"name":              routeName,
			"modelNameOverride": effectiveModelID(route),
		}
		g, gap := resolveGuardrail(mg, route, baseline)
		switch {
		case route.ModelSource == agentsv1alpha1.ModelSourceImported:
			unguarded = append(unguarded, unguardedRoute{route: route.Name, gap: gapImportedModel})
		case routeTask(route) == agentsv1alpha1.RouteTaskEmbeddings:
			// Naming a guardrail on an embedding model's call fails the call, so
			// the route carries none rather than a guardrail that breaks it.
			unguarded = append(unguarded, unguardedRoute{route: route.Name, gap: gapEmbeddings})
		case isEmbeddingModel(route):
			// The same model left at task chat. guardrailConfig in its
			// InvokeModel body would fail every call it serves.
			unguarded = append(unguarded, unguardedRoute{route: route.Name, gap: gapEmbeddingModelAsChat})
		case gap != gapNone:
			unguarded = append(unguarded, unguardedRoute{route: route.Name, gap: gap})
		case backendSchemaFor(route) == schemaAWSAnthropic:
			// Its model calls are all InvokeModel, which reads the headers, and
			// the gateway removes the caller's own guardrail config from the body.
			backendRef["headerMutation"] = guardrailHeaders(g)
			backendRef["bodyMutation"] = invokeGuardrailConfigRemoved()
		default:
			// Chat calls go through Converse, which reads only the body. Envoy
			// AI Gateway's extproc applies the mutation after translating the
			// call, and sends on unchanged a body it fails to rewrite, logging
			// the failure (internal/extproc/util.go at v1.3.0).
			backendRef["bodyMutation"] = guardrailBody(g)
		}
		rules = append(rules, map[string]any{
			"matches": []any{
				map[string]any{
					"headers": []any{
						map[string]any{"type": "Exact", "name": aiGatewayModelHeader, "value": route.Name},
					},
				},
			},
			"backendRefs": []any{backendRef},
		})

		if route.RateLimit > 0 {
			rateLimitRules = append(rateLimitRules, map[string]any{
				"clientSelectors": []any{
					map[string]any{
						"headers": []any{
							map[string]any{"name": aiGatewayModelHeader, "value": route.Name},
						},
					},
				},
				"limit": map[string]any{"requests": int64(route.RateLimit), "unit": "Minute"},
			})
		}
	}

	// 6. One AIGatewayRoute holding every rule. Envoy AI Gateway derives the
	//    x-ai-eg-model header from the request body, so the match above routes
	//    on what the caller asked for.
	if err := r.ensureUnstructured(ctx, aiGatewayGV, "AIGatewayRoute", n.namespace, n.gateway, labels, map[string]any{
		"parentRefs": []any{
			map[string]any{"name": n.gateway, "kind": "Gateway", "group": gatewayAPIGV.Group},
		},
		"rules": rules,
	}); err != nil {
		return "", nil, err
	}

	// 7. Rate limits, as one policy on the Gateway with a per-route rule.
	//    Local rather than global: it needs no Redis, matching what the routes
	//    asked for (requests per minute, not tokens).
	if err := r.ensureRateLimitPolicy(ctx, n, labels, rateLimitRules); err != nil {
		return "", nil, err
	}

	return ModelGatewayEndpoint(platform), unguarded, nil
}

// gatewayTargetRef is the policy targetRef shape shared by the traffic policies.
func gatewayTargetRef(name string) map[string]any {
	return map[string]any{"group": gatewayAPIGV.Group, "kind": "Gateway", "name": name}
}

// ensureRateLimitPolicy attaches the per-route request rate limits to the
// Gateway. With no rate-limited route it removes any stale policy, so clearing
// the last limit actually takes effect rather than leaving the old one serving.
func (r *ModelGatewayReconciler) ensureRateLimitPolicy(ctx context.Context, n gatewayNames, labels map[string]string, rules []any) error {
	name := n.gateway + "-ratelimit"
	if len(rules) == 0 {
		return r.deleteUnstructured(ctx, envoyGatewayGV, "BackendTrafficPolicy", n.namespace, name)
	}
	return r.ensureUnstructured(ctx, envoyGatewayGV, "BackendTrafficPolicy", n.namespace, name, labels, map[string]any{
		"targetRefs": []any{gatewayTargetRef(n.gateway)},
		"rateLimit": map[string]any{
			"local": map[string]any{"rules": rules},
		},
	})
}

// ensureUnstructured creates or updates one generated resource.
//
// The write is strict. These resources are Envoy Gateway, Envoy AI Gateway and
// Gateway API kinds, built as unstructured, so nothing in Go holds a field to
// the CRD that stores it. By default the API server drops a field its CRD does
// not define, stores the rest and answers with only a warning: on an AI Gateway
// whose AIGatewayRoute had no bodyMutation, a Converse chat route would serve
// without its guardrail while GuardrailUnenforced read False. Strict, the API
// server refuses the write and names the field, and reconcileSelf reports the
// refusal as Failed. The gatewaycontract suite applies every rendered resource
// to the CRDs of the data-plane versions the operator is built against.
//
// A NoKindMatch means the data-plane CRDs are not installed on this cluster,
// which is a Pending state rather than a failure — so it is mapped to a
// sentinel the caller can recognise.
func (r *ModelGatewayReconciler) ensureUnstructured(ctx context.Context, gv schema.GroupVersion, kind, namespace, name string, labels map[string]string, spec map[string]any) error {
	o := &unstructured.Unstructured{}
	o.SetGroupVersionKind(gv.WithKind(kind))
	o.SetName(name)
	o.SetNamespace(namespace)
	strict := client.WithFieldValidation(r.Client, metav1.FieldValidationStrict)
	_, err := controllerutil.CreateOrUpdate(ctx, strict, o, func() error {
		o.SetLabels(labels)
		return unstructured.SetNestedField(o.Object, spec, "spec")
	})
	if err != nil {
		if isNoKindMatch(err) {
			return errGatewayCRDsNotInstalled
		}
		return fmt.Errorf("ensure %s %s: %w", kind, name, err)
	}
	return nil
}

// deleteUnstructured removes one generated resource, tolerating both an absent
// object and absent CRDs.
func (r *ModelGatewayReconciler) deleteUnstructured(ctx context.Context, gv schema.GroupVersion, kind, namespace, name string) error {
	o := &unstructured.Unstructured{}
	o.SetGroupVersionKind(gv.WithKind(kind))
	o.SetName(name)
	o.SetNamespace(namespace)
	if err := r.Delete(ctx, o); err != nil && !apierrors.IsNotFound(err) && !isNoKindMatch(err) {
		return fmt.Errorf("delete %s %s: %w", kind, name, err)
	}
	return nil
}

func gatewayLabels(platformName string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/managed-by": "eks-agent-platform",
		LabelPlatform:                  platformName,
	}
}

func routeLabels(platformName, modelFamily string) map[string]string {
	l := gatewayLabels(platformName)
	l[LabelModelFamily] = modelFamily
	return l
}

// cleanupGatewayResources is the finalizer counterpart: removes everything
// ensureGatewayResources creates. Tolerates NoKindMatch (data-plane CRDs not
// installed) and NotFound.
//
// The Gateway goes after everything that routes through it, and only the
// EnvoyProxy it names follows. Deleting it first would tear down the Envoy
// Deployment while routes still pointed at it, so in-flight requests would fail
// rather than drain.
func (r *ModelGatewayReconciler) cleanupGatewayResources(ctx context.Context, mg *agentsv1alpha1.ModelGateway) error {
	platform, err := r.resolvePlatform(ctx, mg)
	if err != nil {
		// A Platform deleted before its ModelGateway takes the whole tenant
		// namespace with it, so there is nothing left to reap.
		if errors.Is(err, errPlatformNotFound) {
			return nil
		}
		return err
	}
	n := namesFor(platform)

	// Deleting the Gateway below garbage-collects whatever carries an owner
	// reference to it, and Envoy Gateway deletes the proxy ServiceAccounts its
	// labels select. A tenant-runtime an earlier operator release let Envoy
	// Gateway adopt carries both, so release it first.
	if _, err := releaseTenantServiceAccount(ctx, r.Client, platform); err != nil {
		return err
	}

	for _, route := range mg.Spec.Routes {
		routeName := platform.Name + "-" + route.Name
		if err := r.deleteUnstructured(ctx, aiGatewayGV, "BackendSecurityPolicy", n.namespace, routeName); err != nil {
			return err
		}
		if err := r.deleteUnstructured(ctx, aiGatewayGV, "AIServiceBackend", n.namespace, routeName); err != nil {
			return err
		}
	}
	for _, res := range []struct {
		gv   schema.GroupVersion
		kind string
		name string
	}{
		{envoyGatewayGV, "BackendTrafficPolicy", n.gateway + "-ratelimit"},
		{aiGatewayGV, "AIGatewayRoute", n.gateway},
		{gatewayAPIGV, "BackendTLSPolicy", n.backend + "-tls"},
		{envoyGatewayGV, "Backend", n.backend},
		{envoyGatewayGV, "ClientTrafficPolicy", n.gateway + "-buffer"},
		{gatewayAPIGV, "Gateway", n.gateway},
		{envoyGatewayGV, "EnvoyProxy", n.gateway},
	} {
		if err := r.deleteUnstructured(ctx, res.gv, res.kind, n.namespace, res.name); err != nil {
			return err
		}
	}
	return nil
}

var (
	errGatewayCRDsNotInstalled = errors.New("envoy AI Gateway / Gateway-API CRDs not installed on this cluster")
	errRegionUnset             = errors.New("ModelGatewayReconciler.Region is unset: the Bedrock upstream address and request signing region are both derived from it")
)

// gatewayReconcileResult is what one reconcile pass computed for status.
// A struct rather than another positional return: the endpoint and the
// per-route base URLs are easy to transpose at a call site, and doing so would
// publish a contract that reads plausibly and routes nowhere.
type gatewayReconcileResult struct {
	phase    string
	endpoint string
	// routes is the published client contract, empty until phase is Ready.
	routes []agentsv1alpha1.RouteStatus
	// unguarded names the routes served without a guardrail on every call, and
	// why each is.
	unguarded []unguardedRoute
	// waitingOn says what a Pending pass is waiting for, for the
	// RoutesReconciled message. Empty on every other phase.
	waitingOn string
	// refused is the API server's refusal of a rendered resource, for a Failed
	// pass's RoutesReconciled message. Empty on every other phase.
	refused string
	// dataPlane is what Envoy Gateway reported about the rendered Gateway. Its
	// zero value — no status — is a pass that never rendered one.
	dataPlane dataPlaneState
}

// refusedByAPIServer reports whether a write failed because the API server
// refused the object itself. Strict field validation answers a field the CRD
// does not define with BadRequest. Schema validation answers a value, a list
// longer than its maxItems or a broken CEL rule with Invalid. An admission
// webhook's denial is BadRequest unless the webhook names another status.
// Sending the same object again changes none of those answers.
func refusedByAPIServer(err error) bool {
	return apierrors.IsBadRequest(err) || apierrors.IsInvalid(err)
}

// routesRendered reports whether this pass walked the routes and applied the
// gateway's resources — true for Provisioning as well as Ready, since the
// difference between the two is the data plane, not the routes.
func (res gatewayReconcileResult) routesRendered() bool {
	return res.phase == phaseReady || res.phase == phaseProvisioning
}

// dataPlaneState is the DataPlaneProgrammed condition one pass derived from
// the rendered Gateway's own status.
type dataPlaneState struct {
	status  metav1.ConditionStatus
	reason  string
	message string
}

// The DataPlaneProgrammed condition and its reasons. Programmed is Envoy
// Gateway's word for a Gateway whose Service has an address and whose Envoy
// Deployment has an available replica; GatewayNotProgrammed and
// AwaitingGatewayStatus separate "Envoy Gateway reported the data plane is not
// serving" from "Envoy Gateway has not reported on this generation yet". The
// condition is True only when, on top of Programmed, every Ready Envoy pod
// carries a ready extproc; the reasons for a Programmed Gateway whose pods do
// not are in modelgateway_extproc.go.
const (
	dataPlaneConditionType      = "DataPlaneProgrammed"
	reasonDataPlaneProgrammed   = "Programmed"
	reasonGatewayNotProgrammed  = "GatewayNotProgrammed"
	reasonAwaitingGatewayStatus = "AwaitingGatewayStatus"
	reasonDataPlaneNotRendered  = "NotRendered"

	// reasonResourceRefused is the reason each of the three conditions carries
	// on a Failed pass, one the API server refused a rendered resource on.
	reasonResourceRefused = "ResourceRefused"

	// gatewayProgrammedCondition is the Gateway API condition type read off the
	// rendered Gateway.
	gatewayProgrammedCondition = "Programmed"
)

// Messages for the passes that do not reach a Programmed Gateway.
const (
	gatewayPrerequisitesMessage  = "waiting on Platform or Envoy AI Gateway / Gateway-API CRDs"
	gatewayIdentityWaitMessage   = "waiting on the Platform to bind the gateway's ServiceAccount to the tenant role (status.gatewayPodIdentity)"
	tenantSAReleaseMessage       = "released tenant-runtime from Envoy Gateway, which an earlier operator release let adopt it; the gateway renders once a pass finds it still released"
	dataPlaneNotRenderedMessage  = "no Gateway was rendered this pass, so whether its data plane is serving is unknown"
	dataPlaneRefusedMessage      = "the API server refused one of the gateway's resources this pass, as RoutesReconciled says, so whether its data plane is serving is unknown"
	dataPlaneTroubleshootingHint = "Envoy Gateway's controller log names the cause — for example a proxy ServiceAccount, Deployment or Service it refuses to adopt because it does not own it"
)

// dataPlaneProgrammed reads the rendered Gateway's Programmed condition, the
// one signal that the tenant's Envoy data plane actually exists. Applying the
// Gateway proves nothing about that: Envoy Gateway accepts the object and then
// renders its infrastructure — ServiceAccount, Deployment, Service — on its own
// schedule, and can decline to render any of it. In GatewayNamespace mode it
// declines whenever one of those names is already held by something it did not
// create, and the only trace of that is its own log and a Gateway that never
// reaches Programmed=True. Envoy Gateway sets Programmed=True only once the
// Service has an address and the Envoy Deployment has an available replica, so
// a ModelGateway that waits for it publishes no endpoint for a gateway with no
// pod behind it.
//
// An available replica is still not a pod that can sign: a Programmed Gateway
// is handed on to envoyPodsCanSign, which holds the condition False until every
// Ready Envoy pod carries a ready ai-gateway-extproc.
//
// A Programmed condition written for an earlier generation of the Gateway says
// nothing about the current spec, so it is treated as not yet reported.
func (r *ModelGatewayReconciler) dataPlaneProgrammed(ctx context.Context, n gatewayNames) (dataPlaneState, error) {
	gw := &unstructured.Unstructured{}
	gw.SetGroupVersionKind(gatewayAPIGV.WithKind("Gateway"))
	if err := r.Get(ctx, types.NamespacedName{Namespace: n.namespace, Name: n.gateway}, gw); err != nil {
		if isNoKindMatch(err) {
			return dataPlaneState{}, errGatewayCRDsNotInstalled
		}
		return dataPlaneState{}, fmt.Errorf("read Gateway %s/%s status: %w", n.namespace, n.gateway, err)
	}
	ref := n.namespace + "/" + n.gateway
	conds, _, _ := unstructured.NestedSlice(gw.Object, "status", "conditions")
	for _, c := range conds {
		cond, ok := c.(map[string]any)
		if !ok || cond["type"] != gatewayProgrammedCondition {
			continue
		}
		if observed, _ := cond["observedGeneration"].(int64); observed < gw.GetGeneration() {
			break
		}
		status, _ := cond["status"].(string)
		reason, _ := cond["reason"].(string)
		message, _ := cond["message"].(string)
		if status == string(metav1.ConditionTrue) {
			// Programmed is the precondition, not the answer: it counts an
			// available replica, not one that can sign a request.
			return r.envoyPodsCanSign(ctx, n, message)
		}
		return dataPlaneState{
			status: metav1.ConditionFalse,
			reason: reasonGatewayNotProgrammed,
			message: fmt.Sprintf("Gateway %s is not Programmed (%s: %s), so the tenant's Envoy data plane is not serving; %s",
				ref, reason, message, dataPlaneTroubleshootingHint),
		}, nil
	}
	return dataPlaneState{
		status: metav1.ConditionFalse,
		reason: reasonAwaitingGatewayStatus,
		message: fmt.Sprintf("Envoy Gateway has not reported Programmed for generation %d of Gateway %s; if this persists, check that GatewayClass %s is accepted and the Envoy Gateway controller is running",
			gw.GetGeneration(), ref, gatewayClassName),
	}, nil
}

// reconcileSelf does the substantive work of ModelGatewayReconciler.
// 'Ready' = gateway resources emitted, Envoy Gateway reports the Gateway
// Programmed, and every Ready Envoy pod carries a ready extproc;
// 'Provisioning' = resources emitted, data plane not (yet) serving;
// 'Pending' = waiting on the data-plane CRDs, Platform readiness or the
// gateway's identity binding; error = real failure to retry.
func (r *ModelGatewayReconciler) reconcileSelf(ctx context.Context, mg *agentsv1alpha1.ModelGateway) (gatewayReconcileResult, error) {
	// The Bedrock upstream address is built from the region, so an empty one
	// would emit a Backend pointing at "bedrock-runtime..amazonaws.com" and a
	// BackendSecurityPolicy signing for nowhere. Both would apply cleanly and
	// fail at request time, so refuse to render instead.
	if r.Region == "" {
		return gatewayReconcileResult{}, errRegionUnset
	}

	platform, err := r.resolvePlatform(ctx, mg)
	if err != nil {
		if errors.Is(err, errPlatformNotFound) {
			return gatewayReconcileResult{phase: phasePending}, nil
		}
		return gatewayReconcileResult{}, err
	}
	// Don't emit routes until the Platform itself is Ready. The Platform mints
	// the tenant IAM role the gateway's ServiceAccount is bound to, so before it
	// is Ready the Envoy pod would come up with no path to Bedrock and every
	// request would fail AccessDenied.
	if platform.Status.Phase != phaseReady {
		return gatewayReconcileResult{phase: phasePending, waitingOn: gatewayPrerequisitesMessage}, nil
	}
	// On a cluster where the Platform binds identities with Pod Identity, the
	// gateway's own ServiceAccount must be bound before Envoy Gateway admits a
	// pod under it: the Pod Identity webhook injects credentials at admission
	// only, so an Envoy pod that starts first runs without any until something
	// restarts it — and still reports Programmed. A Platform that publishes no
	// podIdentity binds nothing (no EKS client), and there is nothing to wait for.
	if platform.Status.PodIdentity != nil && platform.Status.GatewayPodIdentity == nil {
		return gatewayReconcileResult{phase: phasePending, waitingOn: gatewayIdentityWaitMessage}, nil
	}

	// An earlier operator release pointed the EnvoyProxy at tenant-runtime, and
	// Envoy Gateway may have adopted it then. Rendering the EnvoyProxy below
	// moves Envoy Gateway onto <platform>-gateway, and the first thing it does
	// after applying that account is delete every other proxy ServiceAccount its
	// labels select — which includes an adopted tenant-runtime. So the rename is
	// only rendered on a pass that found tenant-runtime already clean: a pass
	// that had to release it waits one requeue, and the next one confirms Envoy
	// Gateway did not take it back in between.
	released, err := releaseTenantServiceAccount(ctx, r.Client, platform)
	if err != nil {
		return gatewayReconcileResult{}, err
	}
	if released {
		return gatewayReconcileResult{phase: phasePending, waitingOn: tenantSAReleaseMessage}, nil
	}

	endpoint, unguarded, err := r.ensureGatewayResources(ctx, mg, platform, r.baseline(ctx))
	if err != nil {
		if errors.Is(err, errGatewayCRDsNotInstalled) {
			return gatewayReconcileResult{phase: phasePending, waitingOn: gatewayPrerequisitesMessage}, nil
		}
		// The API server refused a resource as rendered: a field its CRD does
		// not define, or a value its schema does not admit. The data plane
		// installed is not the one the operator renders for, and a retry sends
		// the same object, so the pass reports Failed and names the refusal
		// rather than leave the last pass's status standing, Ready and every
		// route guarded among it. The error still goes back for the retry and
		// the reconcile-error count.
		if refusedByAPIServer(err) {
			return gatewayReconcileResult{phase: phaseFailed, refused: err.Error()}, err
		}
		return gatewayReconcileResult{}, err
	}
	dataPlane, err := r.dataPlaneProgrammed(ctx, namesFor(platform))
	if err != nil {
		// The Gateway kind was there a moment ago for the apply; if its CRD has
		// gone since, this is the same bootstrap ordering as above, not a fault.
		if errors.Is(err, errGatewayCRDsNotInstalled) {
			return gatewayReconcileResult{phase: phasePending, waitingOn: gatewayPrerequisitesMessage}, nil
		}
		// A failed Envoy pod read is retried as an error, and it also comes
		// back with a state to write: Provisioning with the condition Unknown,
		// which withdraws the endpoint and routes of a gateway that was Ready
		// instead of leaving them published for as long as the read fails.
		if dataPlane.reason == reasonEnvoyPodsUnreadable {
			return gatewayReconcileResult{
				phase:     phaseProvisioning,
				unguarded: unguarded,
				dataPlane: dataPlane,
			}, err
		}
		return gatewayReconcileResult{}, err
	}
	res := gatewayReconcileResult{
		phase:     phaseProvisioning,
		unguarded: unguarded,
		dataPlane: dataPlane,
	}
	if dataPlane.status != metav1.ConditionTrue {
		// The routes are applied and nothing serves them. Publishing the
		// endpoint or the route contract now would hand tenants a base URL with
		// no pod behind it, which is the failure this phase exists to name.
		return res, nil
	}
	res.phase = phaseReady
	res.endpoint = endpoint
	res.routes = routeStatuses(mg, platform)
	return res, nil
}

// guardrailConditionType is the condition naming the routes served without a
// guardrail on every call.
const guardrailConditionType = "GuardrailUnenforced"

// guardrailCondition reports what this reconcile learned about routes served
// without a guardrail — including that it learned nothing.
//
// The three statuses are three different sentences. True names the routes and
// why each is unguarded. False says the routes were walked and none of them
// is. Unknown says either that the walk did not happen, which is every path
// that returns before ensureGatewayResources, or that the API server refused a
// resource it rendered, so what the data plane serves is not what was walked.
// A reader who cannot tell either from False is reading a safety claim the
// operator never made.
func guardrailCondition(mg *agentsv1alpha1.ModelGateway, res gatewayReconcileResult) metav1.Condition {
	cond := metav1.Condition{
		Type:               guardrailConditionType,
		LastTransitionTime: metav1.Now(),
		ObservedGeneration: mg.Generation,
	}
	switch {
	case res.phase == phaseFailed:
		cond.Status = metav1.ConditionUnknown
		cond.Reason = reasonResourceRefused
		cond.Message = "the API server refused one of the gateway's resources this tick, as RoutesReconciled says, so whether any route is served without a guardrail is unknown"
	case !res.routesRendered():
		cond.Status = metav1.ConditionUnknown
		cond.Reason = "RoutesNotEvaluated"
		cond.Message = "the gateway's routes were not reached this tick, so whether any route is served without a guardrail is unknown"
	case len(res.unguarded) > 0:
		cond.Status = metav1.ConditionTrue
		cond.Reason = "RoutesUnguarded"
		cond.Message = unguardedMessage(res.unguarded)
	default:
		cond.Status = metav1.ConditionFalse
		cond.Reason = "AllRoutesGuarded"
		cond.Message = "every route carries a guardrail on every call it serves"
	}
	return cond
}

// unguardedMessage names the unguarded routes grouped by why, in the order
// guardrailGaps lists the gaps.
func unguardedMessage(unguarded []unguardedRoute) string {
	parts := make([]string, 0, len(guardrailGaps))
	for _, g := range guardrailGaps {
		var routes []string
		for _, u := range unguarded {
			if u.gap == g.gap {
				routes = append(routes, u.route)
			}
		}
		if len(routes) > 0 {
			parts = append(parts, fmt.Sprintf("%s (%s)", strings.Join(routes, ", "), g.text))
		}
	}
	return "served without a guardrail on every call: " + strings.Join(parts, "; ")
}

// modelGatewayApplyStatus writes the computed phase + endpoint + routes +
// conditions.
func (r *ModelGatewayReconciler) modelGatewayApplyStatus(ctx context.Context, mg *agentsv1alpha1.ModelGateway, res gatewayReconcileResult) error {
	phase := res.phase
	mg.Status.Phase = phase
	mg.Status.Endpoint = res.endpoint
	// Cleared rather than left stale on a non-Ready pass: a published base URL
	// is a claim that the route is reachable there, and holding the last good
	// one through a failed reconcile makes an unreachable gateway look served.
	mg.Status.Routes = res.routes
	mg.Status.ObservedGeneration = mg.Generation
	cond := metav1.Condition{
		Type:               "RoutesReconciled",
		Status:             metav1.ConditionTrue,
		Reason:             "Reconciled",
		Message:            fmt.Sprintf("%d route(s) reconciled", len(mg.Spec.Routes)),
		LastTransitionTime: metav1.Now(),
		ObservedGeneration: mg.Generation,
	}
	switch {
	case res.phase == phaseFailed:
		cond.Status = metav1.ConditionFalse
		cond.Reason = reasonResourceRefused
		cond.Message = boundedConditionMessage(res.refused)
	case !res.routesRendered():
		cond.Status = metav1.ConditionFalse
		cond.Reason = phasePending
		cond.Message = res.waitingOn
		if cond.Message == "" {
			cond.Message = gatewayPrerequisitesMessage
		}
	}
	upsertCondition(&mg.Status.Conditions, cond)

	// Whether the rendered routes have anything serving them. Ready requires
	// True here; Provisioning is every pass where it is False, and the reason
	// and message carry Envoy Gateway's own account of why.
	upsertCondition(&mg.Status.Conditions, dataPlaneCondition(mg, res))

	// Surface every route served without a guardrail on every call, so an
	// unguarded route is visible rather than silent: an imported route, an
	// embeddings route, a route no guardrail resolves for, and a route whose
	// guardrail names no numbered version.
	//
	// False on this condition is a positive safety claim — it says the gateway
	// puts a guardrail on every call of every route (a Converse call keeps it
	// only while the gateway can rewrite its body, which SECURITY.md states) —
	// and the value that produces it
	// is an empty list. An empty list is also what every path that returns before
	// the routes are walked leaves behind: no Platform, a Platform not yet
	// Ready, the Gateway-API CRDs absent. Reporting False there would answer a
	// question about guardrails from a reconcile that never reached one, which
	// is the same wrong answer whether the routes are safe or not. A pass the
	// API server refused a resource on walked the routes, but what the data
	// plane serves is not what it walked, so False there is the same wrong
	// answer.
	//
	// Unknown is what separates them, in the shape burnRateCondition uses for an
	// absent signal: it is not a claim about the routes, it is the absence of
	// one.
	upsertCondition(&mg.Status.Conditions, guardrailCondition(mg, res))

	return r.Status().Update(ctx, mg)
}

// dataPlaneCondition is the DataPlaneProgrammed condition for one pass. A pass
// that rendered no Gateway has nothing to report on, and says so as Unknown
// rather than as a False that would read as Envoy Gateway refusing it. Nor has
// a pass that stopped at a resource the API server refused: it may have applied
// the Gateway, but it never read it back.
func dataPlaneCondition(mg *agentsv1alpha1.ModelGateway, res gatewayReconcileResult) metav1.Condition {
	cond := metav1.Condition{
		Type:               dataPlaneConditionType,
		Status:             res.dataPlane.status,
		Reason:             res.dataPlane.reason,
		Message:            res.dataPlane.message,
		LastTransitionTime: metav1.Now(),
		ObservedGeneration: mg.Generation,
	}
	switch {
	case res.phase == phaseFailed:
		cond.Status = metav1.ConditionUnknown
		cond.Reason = reasonResourceRefused
		cond.Message = dataPlaneRefusedMessage
	case !res.routesRendered() || cond.Status == "":
		cond.Status = metav1.ConditionUnknown
		cond.Reason = reasonDataPlaneNotRendered
		cond.Message = dataPlaneNotRenderedMessage
	}
	return cond
}
