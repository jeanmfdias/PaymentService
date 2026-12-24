package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"desafio/api/internal/refund"
)

var (
	_ refund.Gateway = (*Atlas)(nil)
	_ refund.Gateway = (*Boreal)(nil)
)

// Refund usa o RefundID como Idempotency-Key: repetir devolve o mesmo estorno.
func (a *Atlas) Refund(ctx context.Context, in refund.Request) refund.Result {
	body, err := json.Marshal(map[string]int64{"amount": in.Amount})
	if err != nil {
		return refund.Result{Outcome: refund.OutcomeNotProcessed, Err: err}
	}
	target := a.baseURL + "/atlas/charges/" + url.PathEscape(in.ChargeReference) + "/refunds"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return refund.Result{Outcome: refund.OutcomeNotProcessed, Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", in.RefundID)
	req.GetBody = nil // sem reenvio automático, como em Charge

	var reply atlasCharge // mesmo formato: id, status e error
	status, err := a.do(req, &reply)
	if err != nil {
		return refund.Result{Outcome: refund.OutcomeUnknown, Err: err}
	}
	if status == http.StatusOK && reply.ID != "" && reply.Status == "succeeded" {
		return refund.Result{Outcome: refund.OutcomeSucceeded, Reference: reply.ID}
	}
	return refund.Result{
		Outcome: atlasRefundOutcome(status, reply.code()),
		Err:     fmt.Errorf("estorno no atlas: status %d, código %q", status, reply.code()),
	}
}

// atlasRefundOutcome só confia em uma recusa que traga o código de erro do Atlas:
// um proxy pode responder 503 ou 4xx depois de repassar o pedido.
func atlasRefundOutcome(status int, code string) refund.Outcome {
	switch {
	case code == "", status == http.StatusConflict, status == http.StatusRequestTimeout:
		return refund.OutcomeUnknown
	// Problema nosso ou passageiro, e não deste estorno: vale repetir.
	case status == http.StatusServiceUnavailable, status == http.StatusTooManyRequests,
		status == http.StatusUnauthorized, status == http.StatusForbidden:
		return refund.OutcomeNotProcessed
	case status >= 400 && status < 500:
		return refund.OutcomeRefused
	}
	return refund.OutcomeUnknown
}

// Refund não pode ser repetido depois de uma dúvida: seriam dois estornos.
func (b *Boreal) Refund(ctx context.Context, in refund.Request) refund.Result {
	reply, err := b.post(ctx, "/boreal/transact", url.Values{
		"type": {"refund"}, "transactionid": {in.ChargeReference}, "amount": {decimal(in.Amount)},
	})
	if err != nil {
		return refund.Result{Outcome: refund.OutcomeUnknown, Err: err}
	}
	id := reply.Get("transactionid")
	switch reply.Get("response") {
	case "1":
		if id == "" {
			return refund.Result{Outcome: refund.OutcomeUnknown, Err: errors.New("boreal estornou sem transactionid")}
		}
		return refund.Result{Outcome: refund.OutcomeSucceeded, Reference: id}
	case "2", "3":
		return refund.Result{Outcome: refund.OutcomeRefused,
			Err: fmt.Errorf("boreal recusou o estorno: código %q, %q", reply.Get("response_code"), reply.Get("responsetext"))}
	}
	return refund.Result{Outcome: refund.OutcomeUnknown, Err: fmt.Errorf("estorno no boreal: response %q", reply.Get("response"))}
}
