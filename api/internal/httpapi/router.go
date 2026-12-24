// Package httpapi define as rotas HTTP. Regra de negócio não entra aqui.
package httpapi

import (
	"log/slog"
	"net/http"
)

// Services são os domínios que as rotas atendem.
type Services struct {
	Payments PaymentService
	Refunds  RefundService
	Webhooks WebhookService
}

func NewRouter(log *slog.Logger, s Services) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	p := paymentHandler{log: log, service: s.Payments}
	mux.HandleFunc("POST /v1/payments", p.create)
	mux.HandleFunc("GET /v1/payments/{id}", p.get)

	r := refundHandler{log: log, service: s.Refunds}
	mux.HandleFunc("POST /v1/payments/{id}/refunds", r.create)
	mux.HandleFunc("GET /v1/refunds/{id}", r.get)

	mux.HandleFunc("POST /webhooks/{gateway}", webhookHandler{log: log, service: s.Webhooks}.receive)
	return mux
}
