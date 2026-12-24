package gateway

import (
	"net/http"
	"time"

	"desafio/api/internal/payment"
)

const (
	// Timeout é o tempo total de uma chamada, incluindo ler a resposta.
	Timeout = 5 * time.Second

	maxResponseBytes = 1 << 20
)

func newClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		// Seguir um redirecionamento poderia repetir a cobrança em outro lugar.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func unknown(err error) payment.ChargeResult {
	return payment.ChargeResult{Outcome: payment.OutcomeUnknown, Err: err}
}

func notProcessed(err error) payment.ChargeResult {
	return payment.ChargeResult{Outcome: payment.OutcomeNotProcessed, Err: err}
}

// accepted é um sucesso que não deu para ler inteiro: ainda é preciso consultar,
// mas há indício de cobrança.
func accepted(reference string, err error) payment.ChargeResult {
	return payment.ChargeResult{Outcome: payment.OutcomeUnknown, Accepted: true, Reference: reference, Err: err}
}
