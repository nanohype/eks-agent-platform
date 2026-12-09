/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// sdkError is an error in the shape the AWS SDK returns from an operation AWS
// answered with an error: an OperationError naming the call, around a
// ResponseError carrying the request ID and HTTP status, around the API error.
func sdkError(service, operation, requestID string, apiErr error) error {
	return &smithy.OperationError{
		ServiceID:     service,
		OperationName: operation,
		Err: &awshttp.ResponseError{
			ResponseError: &smithyhttp.ResponseError{
				Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusForbidden}},
				Err:      apiErr,
			},
			RequestID: requestID,
		},
	}
}

// sdkTagsRefusal is a refused ListTagsForResource on a schedule group, wrapped
// as convergeScheduleGroupTags wraps it, with the request ID AWS gave the call.
func sdkTagsRefusal(requestID string) error {
	return fmt.Errorf("list tags on schedule group development-ir: %w",
		sdkError("Scheduler", "ListTagsForResource", requestID, &smithy.GenericAPIError{
			Code:    "AccessDeniedException",
			Message: "User: arn:aws:sts::123456789012:assumed-role/operator/session is not authorized to perform: scheduler:ListTagsForResource",
		}))
}

func TestConditionErrorText(t *testing.T) {
	t.Run("an API error reads the same whatever call returned it", func(t *testing.T) {
		first, second := sdkTagsRefusal("9a3c-first"), sdkTagsRefusal("51d7-second")
		if !strings.Contains(first.Error(), "9a3c-first") {
			t.Fatalf("the fixture must carry its request ID the way the SDK's text does: %q", first.Error())
		}
		got := conditionErrorText(first)
		if again := conditionErrorText(second); got != again {
			t.Errorf("two refusals differing only in request ID rendered differently:\n%q\n%q", got, again)
		}
		want := "Scheduler ListTagsForResource: AccessDeniedException: User: arn:aws:sts::123456789012:assumed-role/operator/session is not authorized to perform: scheduler:ListTagsForResource"
		if got != want {
			t.Errorf("got %q\nwant %q", got, want)
		}
	})

	t.Run("a typed API error is named by its code", func(t *testing.T) {
		err := sdkError("IAM", "CreateRole", "c0ffee", &iamtypes.LimitExceededException{Message: aws.String("Cannot exceed quota for RolesPerAccount: 1000")})
		if got, want := conditionErrorText(err), "IAM CreateRole: LimitExceeded: Cannot exceed quota for RolesPerAccount: 1000"; got != want {
			t.Errorf("got %q want %q", got, want)
		}
	})

	t.Run("a call AWS did not answer is named without the transport error", func(t *testing.T) {
		err := &smithy.OperationError{
			ServiceID:     "Scheduler",
			OperationName: "TagResource",
			Err:           &smithyhttp.RequestSendError{Err: errors.New("read tcp 10.0.1.5:43210->52.94.0.1:443: read: connection reset by peer")},
		}
		if got, want := conditionErrorText(err), "Scheduler TagResource failed without an AWS error code"; got != want {
			t.Errorf("got %q want %q", got, want)
		}
	})

	t.Run("an error from no AWS call is rendered as it is", func(t *testing.T) {
		err := errors.New(`eval runtime namespace "evals": serviceaccounts "eval-ir" is forbidden`)
		if got := conditionErrorText(err); got != err.Error() {
			t.Errorf("got %q want %q", got, err.Error())
		}
	})
}

// A message within a condition's cap is kept as it is, and one over it is cut
// to exactly the cap, the cut marked, counting characters as the schema does:
// a message of multi-byte characters is longer in bytes than in characters,
// and a cut inside one would not be valid text.
func TestBoundedConditionMessageFitsTheCondition(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
	}{
		{"short", "ensure AIGatewayRoute p-gateway: refused"},
		{"exactly the cap", strings.Repeat("x", conditionMessageMax)},
		{"one past the cap", strings.Repeat("x", conditionMessageMax+1)},
		{"multi-byte characters past the cap", strings.Repeat("é", conditionMessageMax+10)},
		{"the cap in characters, over it in bytes", strings.Repeat("é", conditionMessageMax)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := boundedConditionMessage(tc.in)
			if !utf8.ValidString(got) {
				t.Fatal("the bounded message is not valid UTF-8")
			}
			n := utf8.RuneCountInString(got)
			if n > conditionMessageMax {
				t.Fatalf("the bounded message is %d characters, over the %d a condition holds", n, conditionMessageMax)
			}
			if utf8.RuneCountInString(tc.in) <= conditionMessageMax {
				if got != tc.in {
					t.Errorf("a message within the cap was changed")
				}
				return
			}
			if n != conditionMessageMax || !strings.HasSuffix(got, conditionMessageCut) {
				t.Errorf("a message over the cap reads %d characters ending %q, want %d ending with the cut marked",
					n, got[len(got)-min(len(got), 40):], conditionMessageMax)
			}
			if !strings.HasPrefix(tc.in, strings.TrimSuffix(got, conditionMessageCut)) {
				t.Error("the bounded message is not the start of the original")
			}
		})
	}
}
