// Package akka talks to the Akka partner API (https://api.akka.finance/partner/v1):
// one call returns the route and the transaction for it.
package akka

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/IceCreamSwapCom/dex-aggregator-competitiveness/internal/aggregator"
	"github.com/IceCreamSwapCom/dex-aggregator-competitiveness/internal/upstream"
)

// Adapter implements aggregator.Aggregator for Akka.
type Adapter struct{ up *upstream.Client }

// New returns the adapter. up must send the `apikey` header: the partner API
// has no keyless tier.
func New(up *upstream.Client) *Adapter { return &Adapter{up: up} }

func (a *Adapter) ID() string { return "akka" }

type quoteResponse struct {
	DstAmount       upstream.Num `json:"dstAmount"`
	AllowanceTarget *string      `json:"allowanceTarget"` // null for a native input
	Tx              struct {
		To    string       `json:"to"`
		Data  string       `json:"data"`
		Value upstream.Num `json:"value"`
	} `json:"tx"`
}

func (a *Adapter) Quote(ctx context.Context, req aggregator.Request) (*aggregator.Quote, error) {
	// Exactly these parameters: the API refuses any it does not know, so it
	// gets no gas price. Its balance and allowance checks only add `issues`
	// to the answer, they do not refuse the quote.
	q := url.Values{
		"src":       {req.TokenIn}, // the native coin is 0xEeee…EEeE here too
		"dst":       {req.TokenOut},
		"amount":    {req.Amount},
		"payer":     {req.Taker},
		"recipient": {req.Taker},
		"slippage":  {strconv.FormatFloat(aggregator.SlippagePercent(req.SlippageBps), 'f', -1, 64)}, // 0.5 = 50 bps
	}
	body, err := a.up.Get(ctx, "/"+strconv.FormatUint(req.ChainID, 10)+"/quote?"+q.Encode())
	if err != nil {
		return nil, mapError(err)
	}
	return parseQuote(body, aggregator.IsNative(req.TokenIn))
}

func parseQuote(body []byte, nativeIn bool) (*aggregator.Quote, error) {
	var r quoteResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, aggregator.Errorf(aggregator.CodeInvalid, "akka sent an unreadable answer")
	}
	amountOut, ok := r.DstAmount.Uint()
	if !ok {
		return nil, aggregator.Errorf(aggregator.CodeInvalid, "akka sent no dstAmount")
	}
	q := &aggregator.Quote{AmountOut: amountOut, Tx: aggregator.Tx{To: r.Tx.To, Data: r.Tx.Data, Value: "0"}, Raw: body}
	if v, ok := r.Tx.Value.Uint(); ok {
		q.Tx.Value = v
	}
	if !nativeIn {
		// The router pulls the tokens; the answer also names it as allowanceTarget.
		q.Spender = r.Tx.To
		if r.AllowanceTarget != nil && *r.AllowanceTarget != "" {
			q.Spender = *r.AllowanceTarget
		}
	}
	return q, nil
}

// mapError turns a non-2xx answer ({"statusCode","message","error"}, where
// message is a string or a list of them) into an *aggregator.Error. An unknown
// token (404 "Token not found") and "no route" mean Akka cannot do the trade.
// Transport and context errors pass through.
func mapError(err error) error {
	var se *upstream.StatusError
	if !errors.As(err, &se) {
		return err
	}
	msg := errorMessage(se.Body)
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "no route") || (se.Status == http.StatusNotFound && strings.Contains(lower, "token not found")) {
		return aggregator.NoRoute(msg)
	}
	return aggregator.HTTPError("akka", se, msg)
}

// errorMessage reads `message`, which is a string or a list of strings, or
// else the gateway's `error_msg` (its rate limit, for example).
func errorMessage(body []byte) string {
	var e struct {
		Message  json.RawMessage `json:"message"`
		ErrorMsg string          `json:"error_msg"`
	}
	if json.Unmarshal(body, &e) != nil {
		return ""
	}
	var one string
	if json.Unmarshal(e.Message, &one) == nil && one != "" {
		return one
	}
	var many []string
	if json.Unmarshal(e.Message, &many) == nil && len(many) > 0 {
		return strings.Join(many, "; ")
	}
	return e.ErrorMsg
}
