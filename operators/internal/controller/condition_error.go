/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"errors"
	"unicode/utf8"

	"github.com/aws/smithy-go"
)

// conditionMessageMax is the longest message a status condition holds. The
// CRDs take metav1.Condition's schema, which caps message at 32768 characters,
// and the API server refuses a status write carrying a longer one whole, so
// the condition that would have reported a failure is never written.
const conditionMessageMax = 32768

// conditionMessageCut ends a message cut to fit.
const conditionMessageCut = " … (cut to fit the condition; the operator's log has the whole text)"

// boundedConditionMessage returns s, or s cut to fit a condition's message
// with the cut marked. upsertCondition applies it to every condition: a message
// carrying text another system wrote, such as the API server's refusal of a
// rendered resource or an AWS error, has no length of its own to trust. Cut by
// characters, as the schema counts them, never inside one.
func boundedConditionMessage(s string) string {
	if utf8.RuneCountInString(s) <= conditionMessageMax {
		return s
	}
	keep := conditionMessageMax - utf8.RuneCountInString(conditionMessageCut)
	return string([]rune(s)[:keep]) + conditionMessageCut
}

// conditionErrorText renders a failed pass's error for a status condition's
// message.
//
// A condition's message has to read the same on every pass its failure
// persists. The Platform watch takes every status write, so a write that
// changes a message re-enqueues the Platform at once, and a message that
// changes on every call turns a persistent failure into a reconcile loop that
// repeats each AWS call as fast as AWS answers it. An AWS SDK error's text
// changes on every call, because it carries the ID AWS gave the request.
//
// So the error of an AWS call is rendered as the service and operation called
// and the API error's code and message, which IAM, EKS and EventBridge
// Scheduler word the same for every call refused the same way. A call that
// failed without an API error, such as one whose connection failed, is named
// without the transport error's text, which can carry a connection's local
// port. Any other error is rendered as it is. The full error goes to the log
// and the warning event, which no watch reads.
func conditionErrorText(err error) string {
	var opErr *smithy.OperationError
	if !errors.As(err, &opErr) {
		return err.Error()
	}
	call := opErr.Service() + " " + opErr.Operation()
	var apiErr smithy.APIError
	if !errors.As(opErr, &apiErr) {
		return call + " failed without an AWS error code"
	}
	return call + ": " + apiErr.ErrorCode() + ": " + apiErr.ErrorMessage()
}
