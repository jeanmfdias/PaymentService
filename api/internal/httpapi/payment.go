package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"desafio/api/internal/idempotency"
	"desafio/api/internal/payment"
)

// PaymentService é o que as rotas exigem do domínio.
type PaymentService interface {
	Create(ctx context.Context, key string, in payment.CreateInput) (payment.Payment, error)
	Get(ctx context.Context, id string) (payment.Payment, error)
}

type paymentHandler struct {
	log     *slog.Logger
	service PaymentService
}

// As respostas são estruturas próprias, para que um campo novo no domínio, ou
// o cardToken, nunca apareça na API sem querer.
type createPaymentResponse struct {
	ID     string         `json:"id"`
	Status payment.Status `json:"status"`
}

type paymentResponse struct {
	ID             string            `json:"id"`
	Status         payment.Status    `json:"status"`
	Amount         int64             `json:"amount"`
	Currency       string            `json:"currency"`
	RefundedAmount int64             `json:"refundedAmount"`
	Attempts       []attemptResponse `json:"attempts"`
}

type attemptResponse struct {
	ID                string  `json:"id"`
	Gateway           string  `json:"gateway"`
	Status            string  `json:"status"`
	DeclineCode       *string `json:"declineCode"`
	ProviderReference *string `json:"providerReference"`
}

func (h paymentHandler) create(w http.ResponseWriter, r *http.Request) {
	var in payment.CreateInput
	if err := readJSON(w, r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request",
			"o corpo deve ser um JSON com amount (inteiro, em centavos), currency, cardToken e customerRef")
		return
	}
	p, err := h.service.Create(r.Context(), r.Header.Get("Idempotency-Key"), in)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, createPaymentResponse{ID: p.ID, Status: p.Status})
}

func (h paymentHandler) get(w http.ResponseWriter, r *http.Request) {
	p, err := h.service.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toPaymentResponse(p))
}

func (h paymentHandler) fail(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, payment.ErrInvalid):
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, idempotency.ErrInvalidKey):
		writeError(w, http.StatusBadRequest, "invalid_idempotency_key", err.Error())
	case errors.Is(err, idempotency.ErrKeyReused):
		writeError(w, http.StatusConflict, "idempotency_key_reused", err.Error())
	case errors.Is(err, payment.ErrNotFound):
		writeError(w, http.StatusNotFound, "payment_not_found", err.Error())
	default:
		h.log.ErrorContext(r.Context(), "falha ao atender pedido", "route", r.Pattern, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "erro interno, tente de novo com a mesma Idempotency-Key")
	}
}

func toPaymentResponse(p payment.Payment) paymentResponse {
	attempts := make([]attemptResponse, 0, len(p.Attempts)) // vazio vira [], não null
	for _, a := range p.Attempts {
		attempts = append(attempts, attemptResponse{ID: a.ID, Gateway: a.Gateway, Status: string(a.Status),
			DeclineCode: nullable(a.DeclineCode), ProviderReference: nullable(a.ProviderReference)})
	}
	return paymentResponse{ID: p.ID, Status: p.Status, Amount: p.Amount, Currency: p.Currency,
		RefundedAmount: p.RefundedAmount, Attempts: attempts}
}

func nullable(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}
