// Package httpapi define as rotas HTTP. Regra de negócio não entra aqui.
package httpapi

import (
	"log/slog"
	"net/http"
)

func NewRouter(log *slog.Logger, payments PaymentService) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	p := paymentHandler{log: log, service: payments}
	mux.HandleFunc("POST /v1/payments", p.create)
	mux.HandleFunc("GET /v1/payments/{id}", p.get)
	return mux
}
