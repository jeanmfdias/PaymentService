package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"desafio/api/internal/payment"
)

// Boreal fala formulário, com valores em decimal, e responde sempre HTTP 200.
type Boreal struct {
	baseURL string
	key     string
	client  *http.Client
}

var _ payment.Gateway = (*Boreal)(nil)

func NewBoreal(baseURL, key string, timeout time.Duration) *Boreal {
	return &Boreal{baseURL: baseURL, key: key, client: newClient(timeout)}
}

func (b *Boreal) Name() string { return "boreal" }

// Idempotent é falso: dois pedidos iguais são duas cobranças.
func (b *Boreal) Idempotent() bool { return false }

var borealDeclines = map[string]string{
	"201": payment.DeclineDoNotHonor,
	"202": payment.DeclineInsufficientFunds,
	"252": payment.DeclineStolenCard,
}

func (b *Boreal) Charge(ctx context.Context, in payment.ChargeRequest) payment.ChargeResult {
	reply, err := b.post(ctx, "/boreal/transact", url.Values{
		"type": {"sale"}, "amount": {decimal(in.Amount)}, "currency": {in.Currency},
		"card_token": {in.CardToken}, "orderid": {in.AttemptID},
	})
	if err != nil {
		return unknown(err)
	}
	if reply.Get("response") == "3" {
		return notProcessed(fmt.Errorf("boreal não processou: código %q, %q", reply.Get("response_code"), reply.Get("responsetext")))
	}
	return borealResult(reply)
}

func (b *Boreal) Lookup(ctx context.Context, attemptID string) payment.ChargeResult {
	reply, err := b.post(ctx, "/boreal/query", url.Values{"orderid": {attemptID}})
	if err != nil {
		return unknown(err)
	}
	count, err := strconv.Atoi(reply.Get("count"))
	if err != nil || count < 0 {
		return unknown(fmt.Errorf("consulta ao boreal: count %q, código %q", reply.Get("count"), reply.Get("response_code")))
	}
	if count == 0 {
		return payment.ChargeResult{Outcome: payment.OutcomeNotFound}
	}
	result := borealResult(reply)
	if count > 1 && result.Outcome != payment.OutcomeApproved {
		// A consulta só mostra a última: uma anterior pode ter sido aprovada.
		return accepted("", fmt.Errorf("boreal tem %d cobranças para a mesma tentativa", count))
	}
	return result
}

func borealResult(reply url.Values) payment.ChargeResult {
	id, code := reply.Get("transactionid"), reply.Get("response_code")
	switch reply.Get("response") {
	case "1":
		if id == "" {
			return accepted("", errors.New("boreal aprovou sem transactionid"))
		}
		return payment.ChargeResult{Outcome: payment.OutcomeApproved, Reference: id}
	case "2":
		decline, ok := borealDeclines[code]
		if !ok {
			decline = "boreal_" + code
		}
		return payment.ChargeResult{Outcome: payment.OutcomeDeclined, DeclineCode: decline, Reference: id}
	}
	return unknown(fmt.Errorf("boreal: response %q, código %q", reply.Get("response"), code))
}

func (b *Boreal) post(ctx context.Context, path string, form url.Values) (url.Values, error) {
	form.Set("security_key", b.key)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.baseURL+path, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("montar pedido ao boreal: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := b.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("chamar boreal: %w", err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("ler resposta do boreal: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("boreal: status %d", res.StatusCode)
	}
	reply, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, fmt.Errorf("resposta ilegível do boreal: %w", err)
	}
	return reply, nil
}

// decimal converte centavos em "10.50", sem ponto flutuante.
func decimal(cents int64) string { return fmt.Sprintf("%d.%02d", cents/100, cents%100) }
