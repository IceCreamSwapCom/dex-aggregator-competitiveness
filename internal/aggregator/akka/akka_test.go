package akka

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/IceCreamSwapCom/dex-aggregator-competitiveness/internal/aggregator"
	"github.com/IceCreamSwapCom/dex-aggregator-competitiveness/internal/aggregator/aggtest"
)

// A real answer of GET /42161/quote for 0.01 WETH -> USDC, cut to the fields
// that matter and with the calldata cut. The issue does not refuse the quote.
const quoteFixture = `{"dstAmount":"17257602","tx":{"from":"0xd8da6bf26964af9d7eed9e03e53415d37aa96045","to":"0xfB33E11e44547f31f55CAa5e77028b844a6d6fE3","data":"0x841486d5000000000000000000000000000000000000000000000000002386f26fc10000","value":"0","gasPrice":"20052000","gas":"297564"},"minAmountOut":"17171313","allowanceTarget":"0xfB33E11e44547f31f55CAa5e77028b844a6d6fE3","simulationStatus":"SUCCESS","blockNumber":"527993511","estimatedGasUsed":"247970","issues":[{"code":"INSUFFICIENT_ALLOWANCE","message":"Payer allowance is below the requested sell amount"}],"partnerId":"nordstern"}`

const router = "0xfB33E11e44547f31f55CAa5e77028b844a6d6fE3"

func TestQuote(t *testing.T) {
	a := New(aggtest.Serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/42161/quote" {
			t.Errorf("path = %s", r.URL.Path)
		}
		aggtest.WantQuery(t, r, map[string]string{
			"src": aggtest.WETH, "dst": aggtest.USDC, "amount": "10000000000000000",
			"payer": aggtest.Taker, "recipient": aggtest.Taker, "slippage": "0.5",
		})
		if len(r.URL.Query()) != 6 {
			t.Errorf("query %s has parameters the API refuses", r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(quoteFixture))
	}))
	q, err := a.Quote(context.Background(), aggtest.Request)
	if err != nil {
		t.Fatal(err)
	}
	if q.AmountOut != "17257602" || q.Tx.To != router || q.Spender != router || q.Tx.Value != "0" {
		t.Errorf("quote = %+v", q)
	}
	if err := q.Validate(aggtest.Request); err != nil {
		t.Error(err)
	}
}

func TestNativeIn(t *testing.T) {
	body := strings.Replace(strings.Replace(quoteFixture, `"value":"0"`, `"value":"10000000000000000"`, 1),
		`"allowanceTarget":"`+router+`"`, `"allowanceTarget":null`, 1)
	q, err := parseQuote([]byte(body), true)
	if err != nil {
		t.Fatal(err)
	}
	if q.Spender != "" || q.Tx.Value != "10000000000000000" {
		t.Errorf("quote = %+v", q)
	}
}

func TestErrors(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   aggregator.Code
	}{
		// real answers, path cut
		{404, `{"statusCode":404,"message":"Token not found: 0x000000000000000000000000000000000000dead on chain 42161","error":"Not Found"}`, aggregator.CodeNoRoute},
		{400, `{"statusCode":400,"message":["property foo should not exist"],"error":"Bad Request"}`, aggregator.CodeError},
		{429, `{"error_msg":"Nordstern API rate limit exceeded"}`, aggregator.CodeError},
		{400, `{"statusCode":400,"message":"No route found","error":"Bad Request"}`, aggregator.CodeNoRoute},
		{200, `{"dstAmount":"1.5"}`, aggregator.CodeInvalid},
		{200, `<html>`, aggregator.CodeInvalid},
	} {
		_, err := New(aggtest.Serve(t, aggtest.Answer(tc.status, tc.body))).Quote(context.Background(), aggtest.Request)
		aggtest.WantCode(t, err, tc.want)
	}
}

func TestErrorMessage(t *testing.T) {
	for body, want := range map[string]string{
		`{"message":["a","b"]}`:      "a; b",
		`{"message":"one"}`:          "one",
		`{"error_msg":"rate limit"}`: "rate limit",
		`not json`:                   "",
	} {
		if got := errorMessage([]byte(body)); got != want {
			t.Errorf("errorMessage(%s) = %q, want %q", body, got, want)
		}
	}
}
