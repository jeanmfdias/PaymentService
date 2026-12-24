package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"desafio/api/internal/subscription"
)

type SubscriptionService interface {
	Create(ctx context.Context, key string, in subscription.CreateInput) (subscription.Subscription, error)
	Get(ctx context.Context, id string) (subscription.Subscription, error)
}

// RenewalService processa as assinaturas vencidas até uma data.
type RenewalService interface {
	RunRenewals(ctx context.Context, until time.Time) (int, error)
}

type subscriptionHandler struct {
	log     *slog.Logger
	service SubscriptionService
}

type subscriptionResponse struct {
	ID           string              `json:"id"`
	Status       subscription.Status `json:"status"`
	Amount       int64               `json:"amount"`
	Currency     string              `json:"currency"`
	IntervalDays int                 `json:"intervalDays"`
	NextChargeAt *time.Time          `json:"nextChargeAt"` // null em PAST_DUE
	PaymentIDs   []string            `json:"paymentIds"`
}

func (h subscriptionHandler) create(w http.ResponseWriter, r *http.Request) {
	var in subscription.CreateInput
	if err := readJSON(w, r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request",
			"o corpo deve ser um JSON com amount (inteiro, em centavos), currency, cardToken, customerRef e intervalDays (inteiro)")
		return
	}
	s, err := h.service.Create(r.Context(), r.Header.Get("Idempotency-Key"), in)
	if err != nil {
		fail(w, r, h.log, err)
		return
	}
	writeJSON(w, http.StatusCreated, toSubscriptionResponse(s))
}

func (h subscriptionHandler) get(w http.ResponseWriter, r *http.Request) {
	s, err := h.service.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		fail(w, r, h.log, err)
		return
	}
	writeJSON(w, http.StatusOK, toSubscriptionResponse(s))
}

func toSubscriptionResponse(s subscription.Subscription) subscriptionResponse {
	out := subscriptionResponse{ID: s.ID, Status: s.Status, Amount: s.Amount, Currency: s.Currency,
		IntervalDays: s.IntervalDays, PaymentIDs: make([]string, 0, len(s.Charges))}
	if !s.NextChargeAt.IsZero() {
		out.NextChargeAt = &s.NextChargeAt
	}
	for _, c := range s.Charges {
		out.PaymentIDs = append(out.PaymentIDs, c.PaymentID)
	}
	return out
}

type renewalHandler struct {
	log     *slog.Logger
	service RenewalService
}

type runRenewalsRequest struct {
	Now time.Time `json:"now"`
}

type runRenewalsResponse struct {
	Processed int `json:"processed"`
}

func (h renewalHandler) run(w http.ResponseWriter, r *http.Request) {
	var in runRenewalsRequest
	if err := readJSON(w, r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", `o corpo deve ser {"now": "2027-01-15T12:00:00Z"}`)
		return
	}
	n, err := h.service.RunRenewals(r.Context(), in.Now)
	if err != nil {
		fail(w, r, h.log, err)
		return
	}
	writeJSON(w, http.StatusOK, runRenewalsResponse{Processed: n})
}
