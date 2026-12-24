package httpapi

import (
	"context"
	"log/slog"
	"net/http"

	"desafio/api/internal/refund"
)

type RefundService interface {
	Create(ctx context.Context, paymentID, key string, in refund.CreateInput) (refund.Refund, error)
	Get(ctx context.Context, id string) (refund.Refund, error)
}

type refundHandler struct {
	log     *slog.Logger
	service RefundService
}

type createRefundResponse struct {
	ID     string        `json:"id"`
	Status refund.Status `json:"status"`
}

type refundResponse struct {
	ID        string        `json:"id"`
	PaymentID string        `json:"paymentId"`
	Status    refund.Status `json:"status"`
	Amount    int64         `json:"amount"`
}

func (h refundHandler) create(w http.ResponseWriter, r *http.Request) {
	var in refund.CreateInput
	if err := readJSON(w, r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "o corpo deve ser um JSON com amount (inteiro, em centavos)")
		return
	}
	created, err := h.service.Create(r.Context(), r.PathValue("id"), r.Header.Get("Idempotency-Key"), in)
	if err != nil {
		fail(w, r, h.log, err)
		return
	}
	writeJSON(w, http.StatusAccepted, createRefundResponse{ID: created.ID, Status: created.Status})
}

func (h refundHandler) get(w http.ResponseWriter, r *http.Request) {
	found, err := h.service.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		fail(w, r, h.log, err)
		return
	}
	writeJSON(w, http.StatusOK, refundResponse{ID: found.ID, PaymentID: found.PaymentID, Status: found.Status, Amount: found.Amount})
}
