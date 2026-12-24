package gateway

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"desafio/api/internal/refund"
)

var refundRequest = refund.Request{RefundID: "ref_1", ChargeReference: "at_1", Amount: 505}

type refundCase struct {
	status    int
	body      string
	outcome   refund.Outcome
	reference string
}

func checkRefund(t *testing.T, got refund.Result, tc refundCase) {
	t.Helper()
	if got.Outcome != tc.outcome || got.Reference != tc.reference {
		t.Fatalf("resultado = %+v, esperava %s %q", got, tc.outcome, tc.reference)
	}
}

func TestAtlasRefundOutcomes(t *testing.T) {
	for name, tc := range map[string]refundCase{
		"estornado":           {200, `{"id":"at_re_1","status":"succeeded"}`, refund.OutcomeSucceeded, "at_re_1"},
		"sem id":              {200, `{"status":"succeeded"}`, refund.OutcomeUnknown, ""},
		"status desconhecido": {200, `{"id":"at_re_1","status":"pending"}`, refund.OutcomeUnknown, ""},
		"ilegível":            {200, `{"id":`, refund.OutcomeUnknown, ""},
		"passa do saldo":      {400, `{"error":{"code":"amount_too_large"}}`, refund.OutcomeRefused, ""},
		"sem a cobrança":      {404, `{"error":{"code":"resource_missing"}}`, refund.OutcomeRefused, ""},
		"4xx sem código":      {400, `{}`, refund.OutcomeUnknown, ""},
		"chave já usada":      {409, `{"error":{"code":"idempotency_mismatch"}}`, refund.OutcomeUnknown, ""},
		"fora do ar":          {503, `{"error":{"code":"unavailable"}}`, refund.OutcomeNotProcessed, ""},
		"503 de um proxy":     {503, `{}`, refund.OutcomeUnknown, ""},
		"chave da API errada": {401, `{"error":{"code":"unauthorized"}}`, refund.OutcomeNotProcessed, ""},
		"erro interno":        {500, `{"error":{"code":"x"}}`, refund.OutcomeUnknown, ""},
	} {
		t.Run(name, func(t *testing.T) {
			checkRefund(t, reply(t, tc.status, tc.body).Refund(context.Background(), refundRequest), tc)
		})
	}
}

func TestBorealRefundOutcomes(t *testing.T) {
	for name, tc := range map[string]refundCase{
		"estornado":    {200, "response=1&response_code=100&transactionid=bo_re_1", refund.OutcomeSucceeded, "bo_re_1"},
		"sem id":       {200, "response=1&response_code=100", refund.OutcomeUnknown, ""},
		"recusado":     {200, "response=3&response_code=300&responsetext=Refund", refund.OutcomeRefused, ""},
		"sem response": {200, "<html>", refund.OutcomeUnknown, ""},
		"proxy":        {502, "response=3", refund.OutcomeUnknown, ""},
	} {
		t.Run(name, func(t *testing.T) {
			checkRefund(t, borealReply(t, tc.status, tc.body).Refund(context.Background(), refundRequest), tc)
		})
	}
}

func TestRefundRequests(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = fmt.Sprintf("%s %s %s %s", r.Method, r.URL.Path, r.Header.Get("Idempotency-Key"), body)
	}))
	defer srv.Close()
	NewAtlas(srv.URL, "chave", time.Second).Refund(context.Background(), refundRequest)
	if want := `POST /atlas/charges/at_1/refunds ref_1 {"amount":505}`; got != want {
		t.Errorf("atlas recebeu %q, esperava %q", got, want)
	}
	NewBoreal(srv.URL, "chave", time.Second).Refund(context.Background(), refundRequest)
	if want := "POST /boreal/transact  amount=5.05&security_key=chave&transactionid=at_1&type=refund"; got != want {
		t.Errorf("boreal recebeu %q, esperava %q", got, want)
	}
}

// Uma conexão que cai depois do envio é dúvida, e o net/http não pode reenviar
// sozinho. A primeira chamada deixa a conexão aberta para reuso, que é quando
// ele tentaria.
func TestRefundIsSentOnceWhenConnectionDrops(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if calls.Add(1)%2 == 1 {
			fmt.Fprint(w, "{}")
			return
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	}))
	defer srv.Close()
	for _, g := range []refund.Gateway{NewAtlas(srv.URL, "k", time.Second), NewBoreal(srv.URL, "k", time.Second)} {
		calls.Store(0)
		g.Refund(context.Background(), refundRequest)
		if got := g.Refund(context.Background(), refundRequest); got.Outcome != refund.OutcomeUnknown {
			t.Errorf("%s: %s, esperava UNKNOWN", g.Name(), got.Outcome)
		}
		if n := calls.Load(); n != 2 {
			t.Errorf("%s: %d pedidos, esperava 2", g.Name(), n)
		}
	}
}
