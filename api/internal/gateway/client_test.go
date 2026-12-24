package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"desafio/api/internal/config"
	"desafio/api/internal/payment"
	"desafio/api/internal/refund"
)

// Usa a montagem de produção: o desafio limita a chamada a 5 segundos.
func TestProductionTimeout(t *testing.T) {
	cascade, _, err := New([]config.Gateway{{Name: "atlas", URL: "http://x", Key: "k"}, {Name: "boreal", URL: "http://x", Key: "k"}})
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]time.Duration{
		"atlas": cascade[0].(*Atlas).client.Timeout, "boreal": cascade[1].(*Boreal).client.Timeout,
	} {
		if got <= 0 || got > 5*time.Second {
			t.Errorf("%s: timeout de %v, esperava até 5 s", name, got)
		}
	}
}

// Seguir o redirecionamento repetiria a cobrança ou o estorno em outro endereço.
func TestRedirectIsNotFollowed(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Redirect(w, r, "/outro", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	for _, g := range []Client{NewAtlas(srv.URL, "k", time.Second), NewBoreal(srv.URL, "k", time.Second)} {
		calls.Store(0)
		if got := g.Charge(context.Background(), charge); got.Outcome != payment.OutcomeUnknown {
			t.Errorf("%s, cobrança: %s, esperava UNKNOWN", g.Name(), got.Outcome)
		}
		if got := g.Refund(context.Background(), refundRequest); got.Outcome != refund.OutcomeUnknown {
			t.Errorf("%s, estorno: %s, esperava UNKNOWN", g.Name(), got.Outcome)
		}
		if n := calls.Load(); n != 2 {
			t.Errorf("%s: %d pedidos, esperava 2", g.Name(), n)
		}
	}
}
