/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/athena"
)

// athenaWire answers Athena's JSON protocol from a script, by operation, where
// the SDK's HTTP client would send the request, so everything above it runs as
// it does in production: the real client fills ClientRequestToken and its
// standard retryer decides whether to try again. It throttles the first
// `throttle` StartQueryExecution attempts and records every attempt's body.
type athenaWire struct {
	throttle int

	mu     sync.Mutex
	starts []map[string]any
}

func (w *athenaWire) Do(req *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	switch op := strings.TrimPrefix(req.Header.Get("X-Amz-Target"), "AmazonAthena."); op {
	case "StartQueryExecution":
		var in map[string]any
		if err := json.Unmarshal(body, &in); err != nil {
			return nil, err
		}
		w.mu.Lock()
		w.starts = append(w.starts, in)
		attempt := len(w.starts)
		w.mu.Unlock()
		if attempt <= w.throttle {
			return athenaReply(req, http.StatusBadRequest, `{"__type":"TooManyRequestsException","Message":"Rate exceeded"}`), nil
		}
		return athenaReply(req, http.StatusOK, `{"QueryExecutionId":"qid-1"}`), nil
	case "GetQueryExecution":
		return athenaReply(req, http.StatusOK, `{"QueryExecution":{"QueryExecutionId":"qid-1","Status":{"State":"SUCCEEDED"}}}`), nil
	case "GetQueryResults":
		return athenaReply(req, http.StatusOK,
			`{"ResultSet":{"Rows":[{"Data":[{"VarCharValue":"spend_usd"}]},{"Data":[{"VarCharValue":"150.000000"}]}]}}`), nil
	default:
		return athenaReply(req, http.StatusBadRequest, `{"__type":"InvalidRequestException","Message":"unscripted operation `+op+`"}`), nil
	}
}

// tokens is the ClientRequestToken of each StartQueryExecution attempt, in order.
func (w *athenaWire) tokens() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]string, 0, len(w.starts))
	for _, in := range w.starts {
		token, _ := in["ClientRequestToken"].(string)
		out = append(out, token)
	}
	return out
}

func athenaReply(req *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode:    status,
		Header:        http.Header{"Content-Type": []string{"application/x-amz-json-1.1"}},
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}
}

// wiredBudgetReconciler is a reconciler whose Athena is the real SDK client
// over w. The client keeps the SDK's standard retryer, three attempts, with its
// backoff set to zero so a test does not sleep between them.
func wiredBudgetReconciler(w *athenaWire) *BudgetReconciler {
	return &BudgetReconciler{
		Athena: athena.New(athena.Options{
			Region:      "us-west-2",
			Credentials: aws.AnonymousCredentials{},
			HTTPClient:  w,
			Retryer: retry.NewStandard(func(o *retry.StandardOptions) {
				o.Backoff = retry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
			}),
		}),
		AthenaCfg: AthenaConfig{Workgroup: "cost_wg", Database: "cost_db", CURTableName: "cur_eks_agent_platform"},
	}
}

// TestStartQueryExecutionRetriesAThrottleUnderOneToken: a throttled
// StartQueryExecution is tried again, both attempts carry the one
// ClientRequestToken the SDK filled, and the spend is read from the execution
// they share. With a single attempt the throttle would surface as an unreadable
// spend; with a token per attempt Athena would start a second scan.
func TestStartQueryExecutionRetriesAThrottleUnderOneToken(t *testing.T) {
	wire := &athenaWire{throttle: 1}
	spend, err := wiredBudgetReconciler(wire).querySpendFromAthena(context.Background(), "acme")
	if err != nil {
		t.Fatalf("querySpendFromAthena: %v, want the retry to read the spend", err)
	}
	if spend != "150.000000" {
		t.Errorf("spend %q, want 150.000000 from the shared execution", spend)
	}
	tokens := wire.tokens()
	if len(tokens) != 2 {
		t.Fatalf("StartQueryExecution attempts = %d, want 2: the throttled one and its retry", len(tokens))
	}
	if tokens[0] == "" || tokens[1] != tokens[0] {
		t.Errorf("attempt tokens %q, want one non-empty token on both attempts", tokens)
	}
}

// TestStartQueryExecutionStopsAtTheRetryerBound: a throttle on every attempt
// ends after the standard retryer's three attempts, all under one token, and
// the error names the operation.
func TestStartQueryExecutionStopsAtTheRetryerBound(t *testing.T) {
	wire := &athenaWire{throttle: 3}
	_, err := wiredBudgetReconciler(wire).querySpendFromAthena(context.Background(), "acme")
	if err == nil || !strings.Contains(err.Error(), "athena StartQueryExecution") {
		t.Fatalf("querySpendFromAthena error %v, want the StartQueryExecution throttle once the attempts run out", err)
	}
	tokens := wire.tokens()
	if len(tokens) != 3 {
		t.Fatalf("StartQueryExecution attempts = %d, want the standard retryer's 3", len(tokens))
	}
	for i, token := range tokens {
		if token == "" || token != tokens[0] {
			t.Errorf("attempt %d token %q, want the first attempt's %q", i+1, token, tokens[0])
		}
	}
}
