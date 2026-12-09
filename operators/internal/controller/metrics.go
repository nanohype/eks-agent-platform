/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// killSwitchUnroutedTotal counts reconcile ticks that observed a fired
// kill-switch whose suspension never landed: the breach event was published,
// the grace window elapsed, and the platform is still not Suspended. It rises
// every tick the fault persists (not once per breach) so an alert built on
// increase() stays lit for the whole outage — a rising value means the
// EventBridge→StepFunctions path is broken and the tenant is still spending.
// Labelled by the BudgetPolicy identity so the page names the tenant.
var killSwitchUnroutedTotal = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "agents_killswitch_unrouted_total",
		Help: "Reconcile observations of a fired kill-switch that did not suspend its platform within the grace window (EventBridge→StepFunctions routing failure).",
	},
	[]string{"namespace", "budgetpolicy", "platform"},
)

// fleetReadyAgents is the operator's first-class view of AgentFleet readiness:
// the number of agents whose Deployment reported a ready replica on the last
// reconcile. It is the domain metric behind the persona dashboards'
// fleet-runtime panels — a real operator-emitted series, distinct from the KSM
// projection of AgentFleet.status.readyAgents. Set on every fleet status write
// and cleared when the fleet is deleted so no stale series lingers.
//
// It reads the workloads back rather than counting spec.agents, because the two
// diverge exactly when someone is looking: a fleet rolled onto a broken image
// keeps every declared agent and loses every ready one, and a series carrying
// the declared number stays flat through the outage it was added to show.
var fleetReadyAgents = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "agents_fleet_ready_agents",
		Help: "Agents last observed Ready in an AgentFleet, by fleet.",
	},
	[]string{"namespace", "platform", "fleet"},
)

// evalSuiteScore is the operator's view of an EvalSuite's most recent mean
// score (0..1), the domain metric behind the eval-quality dashboard's score
// panels. Emitted whenever a status write observes a parseable
// EvalSuite.status.lastScore, and removed when it does not — a suite deleted, or
// a run that ended without measuring one. The series tracks the score's
// presence, not only its value: a gauge that outlived the number it mirrors
// would report a passing score for a run that produced none.
var evalSuiteScore = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "agents_eval_suite_score",
		Help: "Most recent mean EvalSuite score (0..1), by suite.",
	},
	[]string{"namespace", "platform", "suite"},
)

// sloBurnRate is the operator's evaluation of an SLOPolicy's error-budget burn,
// normalized per severity tier so one threshold covers windows with different
// factors: 1 means a window pair sits exactly at its factor, above 1 is a
// breach. This is the operator-emitted twin of the KSM projection of
// SLOPolicy.status — the reconciler is the single evaluator, so a dashboard or a
// pager reads the number it computed rather than re-deriving the same PromQL
// against the same data and drifting from the control loop's decision.
var sloBurnRate = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "agents_slo_burn_rate",
		Help: "Normalized error-budget burn per severity tier (>= 1 is a breach of that tier's multi-window burn-rate check).",
	},
	[]string{"namespace", "slopolicy", "platform", "tier"},
)

// sloHoldActive is 1 while a tenant's rollout is held by a deny sync window.
// A gauge, not a counter: the question an operator asks is "is this tenant held
// right now", and a held tenant that nobody notices is the failure mode.
var sloHoldActive = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "agents_slo_hold_active",
		Help: "1 while an SLOPolicy's page-tier breach holds its tenant's ArgoCD auto-sync, 0 otherwise.",
	},
	[]string{"namespace", "slopolicy", "platform"},
)

// sloHoldUnobservedTotal counts reconcile ticks that observed an engaged hold
// whose deny window never appeared on the tenant's AppProject within the grace
// window. It rises every tick the fault persists (not once per breach) so an
// alert built on increase() stays lit for the whole outage. Zero is the only
// healthy value: a rising counter means the hold was decided but never took
// effect, and a burning rollout is still advancing. The exact twin of
// killSwitchUnroutedTotal, for the same reason — publishing a decision is not
// the same as the decision taking effect.
var sloHoldUnobservedTotal = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "agents_slo_hold_unobserved_total",
		Help: "Reconcile observations of an engaged rollout hold whose deny sync window never reached the tenant's AppProject within the grace window.",
	},
	[]string{"namespace", "slopolicy", "platform"},
)

// budgetSpendUnreadableTotal counts reconciles where the spend query failed, so the
// budget was not evaluated at all.
//
// It exists because the failure is otherwise invisible. Reconcile records the error
// on the CR and returns nil, so it never reaches
// controller_runtime_reconcile_errors_total, and eks-gitops' OperatorReconcileErrorRateHigh,
// which reads that counter, cannot see it. Nor can a staleness alert on lastReconciled
// (eks-gitops has proposed AgentBudgetEvaluationStale) say why a budget went unevaluated:
// lastReconciled is written only on the success path, so it stops moving without
// naming the failed spend read.
//
// A tenant whose query fails on every tick from day one is a tenant with no budget
// enforcement, and before this the only evidence was a condition on one CR. Zero is
// the healthy value.
var budgetSpendUnreadableTotal = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "agents_budget_spend_unreadable_total",
		Help: "Reconciles where the tenant's spend could not be read, so the budget was not evaluated and the kill switch could not fire.",
	},
	[]string{"namespace", "budgetpolicy", "platform"},
)

// scheduleGroupTagsUnconvergedTotal counts reconciles where a Platform's
// schedule group exists but its managed tags were not read or set, so its
// schedules' invocations may bill under a PlatformId no budget reads.
//
// It exists for the same reason as budgetSpendUnreadableTotal. The schedule
// group step reports a tag failure on the Platform's ScheduleGroupTagged
// condition and lets the rest of the IAM step run, so the failure never
// reaches controller_runtime_reconcile_errors_total. Zero is the healthy value,
// and the series goes when its Platform does.
var scheduleGroupTagsUnconvergedTotal = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "agents_schedule_group_tags_unconverged_total",
		Help: "Reconciles where a Platform's schedule group tags were not read or set, so its schedules' invocations may bill under a PlatformId no budget reads.",
	},
	[]string{"namespace", "platform"},
)

// evalIdentityUnboundTotal counts reconciles where a step of binding a
// Platform's eval identity failed, so no eval run is submitted for it until a
// later pass binds it.
//
// It exists for the same reason as scheduleGroupTagsUnconvergedTotal. The
// failure is reported on the Platform's EvalIdentityReady condition rather than
// returned, so the Platform's own phase does not wait on its evals, and it
// never reaches controller_runtime_reconcile_errors_total. A pass that finds no
// eval runtime namespace defers rather than fails, and is not counted. Zero is
// the healthy value, and the series goes when its Platform does.
var evalIdentityUnboundTotal = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "agents_eval_identity_unbound_total",
		Help: "Reconciles where binding a Platform's eval identity failed, so no eval run is submitted for it.",
	},
	[]string{"namespace", "platform"},
)

// baselineGuardrailUnreadableTotal counts reads of the cluster's baseline
// guardrail that left every gateway on the guardrail read last, by reason:
// read_failed when the SSM read failed, and not_applicable when SSM answered
// with no guardrail a route can carry (the keys gone or empty, an id with no
// version, a version that is not a number) while the reconciler held one that
// can.
//
// It exists because the failure is otherwise invisible. The ModelGateway
// reconciler keeps the value it read last rather than failing the pass, so the
// failure never reaches controller_runtime_reconcile_errors_total, and no
// gateway's status changes: its routes still carry a guardrail, the one read
// before. Reads that fail at every interval, after an IAM change for instance,
// leave every new version landing-zone publishes unapplied, and a baseline gone
// from SSM is one the next operator start will not find. A read cut short
// because the operator is stopping is not counted. Zero is the healthy value.
var baselineGuardrailUnreadableTotal = newBaselineGuardrailUnreadableTotal()

// baselineUnreadableCounter is agents_baseline_guardrail_unreadable_total with
// one counter per reason, each created with it. A read is counted through its
// reason's field, so every reason counted is one the counter starts with.
type baselineUnreadableCounter struct {
	vec *prometheus.CounterVec
	// readFailed: the read itself failed.
	readFailed prometheus.Counter
	// notApplicable: SSM answered with no baseline a route can carry, while the
	// reconciler held one that can.
	notApplicable prometheus.Counter
}

// newBaselineGuardrailUnreadableTotal builds the counter with every reason
// already at zero. A labelled series is exported only once its label value is
// first used, and increase() over a series that first appears at an event reads
// that event as where it starts, not as an increase, so a rule over a counter
// with no series yet misses the first read it could not use. Creating each
// reason's counter here exports its series from the start.
func newBaselineGuardrailUnreadableTotal() baselineUnreadableCounter {
	vec := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "agents_baseline_guardrail_unreadable_total",
			Help: "Reads of the cluster's baseline guardrail that left every gateway on the one read last: the read failed (reason read_failed), or SSM held no guardrail a route can carry (reason not_applicable).",
		},
		[]string{"reason"},
	)
	return baselineUnreadableCounter{
		vec:           vec,
		readFailed:    vec.WithLabelValues("read_failed"),
		notApplicable: vec.WithLabelValues("not_applicable"),
	}
}

// forgetPlatformSeries drops every series a Platform owns. Called as the
// Platform's finalizer is released, so a deleted Platform leaves no stale count
// behind.
func forgetPlatformSeries(namespace, name string) {
	scheduleGroupTagsUnconvergedTotal.DeleteLabelValues(namespace, name)
	evalIdentityUnboundTotal.DeleteLabelValues(namespace, name)
}

// forgetSLOPolicySeries drops every series an SLOPolicy owns. Called when the CR
// is gone so a deleted objective does not leave a stale burn rate on a dashboard
// forever — the same cleanup fleetReadyAgents and evalSuiteScore do on delete.
func forgetSLOPolicySeries(namespace, name string) {
	labels := prometheus.Labels{"namespace": namespace, "slopolicy": name}
	sloBurnRate.DeletePartialMatch(labels)
	sloHoldActive.DeletePartialMatch(labels)
	sloHoldUnobservedTotal.DeletePartialMatch(labels)
}

func init() {
	ctrlmetrics.Registry.MustRegister(
		killSwitchUnroutedTotal, fleetReadyAgents, evalSuiteScore,
		sloBurnRate, sloHoldActive, sloHoldUnobservedTotal,
		budgetSpendUnreadableTotal, scheduleGroupTagsUnconvergedTotal,
		evalIdentityUnboundTotal, baselineGuardrailUnreadableTotal.vec,
	)
}
