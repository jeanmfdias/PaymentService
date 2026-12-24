package httpapi

import (
	"errors"
	"log/slog"
	"net/http"

	"desafio/api/internal/idempotency"
	"desafio/api/internal/payment"
	"desafio/api/internal/refund"
	"desafio/api/internal/subscription"
	"desafio/api/internal/webhook"
)

// apiErrors traduz os erros do domínio em respostas.
var apiErrors = []struct {
	err    error
	status int
	code   string
}{
	{payment.ErrInvalid, http.StatusBadRequest, "invalid_request"},
	{refund.ErrInvalid, http.StatusBadRequest, "invalid_request"},
	{subscription.ErrInvalid, http.StatusBadRequest, "invalid_request"},
	{idempotency.ErrInvalidKey, http.StatusBadRequest, "invalid_idempotency_key"},
	{idempotency.ErrKeyReused, http.StatusConflict, "idempotency_key_reused"},
	{payment.ErrNotFound, http.StatusNotFound, "payment_not_found"},
	{refund.ErrNotFound, http.StatusNotFound, "refund_not_found"},
	{subscription.ErrNotFound, http.StatusNotFound, "subscription_not_found"},
	{refund.ErrNotRefundable, http.StatusConflict, "payment_not_refundable"},
	{refund.ErrInsufficientBalance, http.StatusUnprocessableEntity, "insufficient_refund_balance"},
	{webhook.ErrUnknownGateway, http.StatusNotFound, "unknown_gateway"},
	{webhook.ErrInvalidSignature, http.StatusUnauthorized, "invalid_signature"},
	{webhook.ErrInvalidEvent, http.StatusBadRequest, "invalid_event"},
}

func fail(w http.ResponseWriter, r *http.Request, log *slog.Logger, err error) {
	for _, e := range apiErrors {
		if errors.Is(err, e.err) {
			writeError(w, e.status, e.code, err.Error())
			return
		}
	}
	log.ErrorContext(r.Context(), "falha ao atender pedido", "route", r.Pattern, "error", err)
	writeError(w, http.StatusInternalServerError, "internal_error", "erro interno, tente de novo com a mesma Idempotency-Key")
}
