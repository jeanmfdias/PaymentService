// Package gateway contém os clientes dos gateways de pagamento.
package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"desafio/api/internal/payment"
)

type Atlas struct {
	baseURL string
	key     string
	client  *http.Client
}

var _ payment.Gateway = (*Atlas)(nil)

func NewAtlas(baseURL, key string, timeout time.Duration) *Atlas {
	return &Atlas{baseURL: baseURL, key: key, client: newClient(timeout)}
}

func (a *Atlas) Name() string { return "atlas" }

func (a *Atlas) Idempotent() bool { return true }

type atlasCharge struct {
	ID     string      `json:"id"`
	Status string      `json:"status"`
	Error  *atlasError `json:"error"`
}

type atlasError struct {
	Code string `json:"code"`
}

func (c atlasCharge) code() string {
	if c.Error == nil {
		return ""
	}
	return c.Error.Code
}

// Charge usa o AttemptID como Idempotency-Key: repetir não cobra de novo.
func (a *Atlas) Charge(ctx context.Context, in payment.ChargeRequest) payment.ChargeResult {
	body, err := json.Marshal(map[string]any{
		"amount": in.Amount, "currency": in.Currency, "card_token": in.CardToken,
		"metadata": map[string]string{"attempt_id": in.AttemptID},
	})
	if err != nil {
		return notProcessed(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.baseURL+"/atlas/charges", bytes.NewReader(body))
	if err != nil {
		return notProcessed(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", in.AttemptID)
	// Com essa chave, o net/http reenviaria sozinho se a conexão caísse, e um 503
	// no reenvio pareceria garantir que nada foi cobrado. Sem GetBody ele não
	// consegue repetir: só o Processor reenvia, depois de consultar.
	req.GetBody = nil

	var charge atlasCharge
	status, err := a.do(req, &charge)
	success := status == http.StatusOK || status == http.StatusAccepted
	if err != nil && success {
		return accepted("", err)
	}
	if err != nil {
		return unknown(err)
	}
	switch {
	case success:
		return charge.result()
	case status == http.StatusPaymentRequired && charge.code() != "":
		return payment.ChargeResult{Outcome: payment.OutcomeDeclined, DeclineCode: charge.code(), Reference: charge.ID}
	// 409: a chave já foi usada, então pode existir uma cobrança. 408 não diz
	// se o pedido chegou a ser processado.
	case status == http.StatusConflict || status == http.StatusRequestTimeout || status == http.StatusPaymentRequired:
		return unknown(fmt.Errorf("atlas: status %d, código %q", status, charge.code()))
	// Só com o código de erro do Atlas: um proxy também responde 503 ou 4xx, e
	// pode fazer isso depois de ter repassado o pedido.
	case charge.code() != "" && (status == http.StatusServiceUnavailable || status >= 400 && status < 500):
		return notProcessed(fmt.Errorf("atlas não processou: status %d, código %q", status, charge.code()))
	}
	return unknown(fmt.Errorf("atlas: status %d", status))
}

func (a *Atlas) Lookup(ctx context.Context, attemptID string) payment.ChargeResult {
	target := a.baseURL + "/atlas/charges?" + url.Values{"attempt_id": {attemptID}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return unknown(err)
	}
	// Ponteiro para distinguir "data": [] de uma resposta sem o campo.
	var found struct {
		Data *[]atlasCharge `json:"data"`
	}
	status, err := a.do(req, &found)
	if err != nil {
		return unknown(err)
	}
	if status != http.StatusOK || found.Data == nil {
		return unknown(fmt.Errorf("consulta ao atlas: status %d", status))
	}
	if len(*found.Data) == 0 {
		return payment.ChargeResult{Outcome: payment.OutcomeNotFound}
	}
	// A Idempotency-Key garante uma cobrança por tentativa.
	return (*found.Data)[0].result()
}

func (c atlasCharge) result() payment.ChargeResult {
	switch {
	case c.ID == "":
	case c.Status == "succeeded":
		return payment.ChargeResult{Outcome: payment.OutcomeApproved, Reference: c.ID}
	case c.Status == "pending":
		return payment.ChargeResult{Outcome: payment.OutcomePending, Reference: c.ID}
	case c.Status == "failed":
		return payment.ChargeResult{Outcome: payment.OutcomeDeclined, DeclineCode: c.code(), Reference: c.ID}
	}
	return accepted(c.ID, fmt.Errorf("atlas: cobrança %q com status %q", c.ID, c.Status))
}

// do devolve o status mesmo quando o corpo é ilegível.
func (a *Atlas) do(req *http.Request, dst any) (int, error) {
	req.Header.Set("Authorization", "Bearer "+a.key)
	res, err := a.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("chamar atlas: %w", err)
	}
	defer res.Body.Close()
	if err := json.NewDecoder(io.LimitReader(res.Body, maxResponseBytes)).Decode(dst); err != nil {
		return res.StatusCode, fmt.Errorf("resposta ilegível do atlas, status %d: %w", res.StatusCode, err)
	}
	return res.StatusCode, nil
}
