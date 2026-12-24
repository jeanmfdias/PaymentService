package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"desafio/api/internal/payment"
)

var charge = payment.ChargeRequest{AttemptID: "att_1", Amount: 1050, Currency: "USD", CardToken: "tok_ok"}

func reply(t *testing.T, status int, body string) *Atlas {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return NewAtlas(srv.URL, "chave", time.Second)
}

func check(t *testing.T, got payment.ChargeResult, outcome payment.Outcome, code, reference string) {
	t.Helper()
	if got.Outcome != outcome || got.DeclineCode != code || got.Reference != reference {
		t.Fatalf("resultado = %+v, esperava %s %q %q", got, outcome, code, reference)
	}
}

func TestAtlasChargeOutcomes(t *testing.T) {
	cases := map[string]struct {
		status          int
		body            string
		outcome         payment.Outcome
		code, reference string
	}{
		"aprovado":            {200, `{"id":"at_1","status":"succeeded"}`, payment.OutcomeApproved, "", "at_1"},
		"pendente":            {202, `{"id":"at_1","status":"pending"}`, payment.OutcomePending, "", "at_1"},
		"recusado":            {402, `{"id":"at_1","status":"failed","error":{"code":"stolen_card"}}`, payment.OutcomeDeclined, "stolen_card", "at_1"},
		"fora do ar":          {503, `{"error":{"code":"unavailable"}}`, payment.OutcomeNotProcessed, "", ""},
		"503 sem código":      {503, `{}`, payment.OutcomeUnknown, "", ""},
		"400 sem código":      {400, `{"error":{}}`, payment.OutcomeUnknown, "", ""},
		"fora do ar sem JSON": {503, `<html>`, payment.OutcomeUnknown, "", ""},
		"pedido inválido":     {400, `{"error":{"code":"invalid_request"}}`, payment.OutcomeNotProcessed, "", ""},
		"chave já usada":      {409, `{"error":{"code":"idempotency_mismatch"}}`, payment.OutcomeUnknown, "", ""},
		"erro interno":        {500, `{}`, payment.OutcomeUnknown, "", ""},
		"proxy sem resposta":  {504, `<html>`, payment.OutcomeUnknown, "", ""},
		"aprovado ilegível":   {200, `{"id":`, payment.OutcomeUnknown, "", ""},
		"aprovado sem id":     {200, `{"status":"succeeded"}`, payment.OutcomeUnknown, "", ""},
		"status desconhecido": {200, `{"id":"at_1","status":"outro"}`, payment.OutcomeUnknown, "", "at_1"},
		"recusado sem motivo": {402, `{}`, payment.OutcomeUnknown, "", ""},
		"redirecionamento":    {307, `{}`, payment.OutcomeUnknown, "", ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			check(t, reply(t, tc.status, tc.body).Charge(context.Background(), charge), tc.outcome, tc.code, tc.reference)
		})
	}
}

func TestAtlasLookupOutcomes(t *testing.T) {
	cases := map[string]struct {
		status          int
		body            string
		outcome         payment.Outcome
		code, reference string
	}{
		"aprovado":       {200, `{"data":[{"id":"at_1","status":"succeeded"}]}`, payment.OutcomeApproved, "", "at_1"},
		"pendente":       {200, `{"data":[{"id":"at_1","status":"pending"}]}`, payment.OutcomePending, "", "at_1"},
		"recusado":       {200, `{"data":[{"id":"at_1","status":"failed","error":{"code":"do_not_honor"}}]}`, payment.OutcomeDeclined, "do_not_honor", "at_1"},
		"não existe":     {200, `{"data":[]}`, payment.OutcomeNotFound, "", ""},
		"sem data":       {200, `{}`, payment.OutcomeUnknown, "", ""},
		"fora do ar":     {503, `{}`, payment.OutcomeUnknown, "", ""},
		"não autorizado": {401, `{}`, payment.OutcomeUnknown, "", ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			check(t, reply(t, tc.status, tc.body).Lookup(context.Background(), "att_1"), tc.outcome, tc.code, tc.reference)
		})
	}
}

func TestAtlasTimeoutAndNetworkErrorAreUnknown(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	slow := NewAtlas(srv.URL, "chave", 50*time.Millisecond)
	check(t, slow.Charge(context.Background(), charge), payment.OutcomeUnknown, "", "")
	check(t, slow.Lookup(context.Background(), "att_1"), payment.OutcomeUnknown, "", "")
	close(release)
	srv.Close()
	check(t, slow.Charge(context.Background(), charge), payment.OutcomeUnknown, "", "")
}

func TestAtlasRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		want := map[string]any{"amount": 1050.0, "currency": "USD", "card_token": "tok_ok", "metadata": map[string]any{"attempt_id": "att_1"}}
		if fmt.Sprint(body) != fmt.Sprint(want) || r.Header.Get("Idempotency-Key") != "att_1" || r.Header.Get("Authorization") != "Bearer chave" {
			t.Errorf("pedido inesperado: %v %v", body, r.Header)
		}
		fmt.Fprint(w, `{"id":"at_1","status":"succeeded"}`)
	}))
	defer srv.Close()
	check(t, NewAtlas(srv.URL, "chave", time.Second).Charge(context.Background(), charge), payment.OutcomeApproved, "", "at_1")
}

// O net/http repete sozinho um POST com Idempotency-Key se uma conexão
// reaproveitada cair. A recusa da repetição esconderia que o primeiro envio pode
// ter cobrado.
func TestAtlasChargeIsSentOnlyOnce(t *testing.T) {
	for name, reset := range map[string]bool{"conexão fechada": false, "conexão resetada": true} {
		t.Run(name, func(t *testing.T) {
			var posts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				switch posts.Add(1) {
				case 1: // deixa uma conexão aberta para a próxima cobrança
					fmt.Fprint(w, `{"id":"at_1","status":"succeeded"}`)
				case 2: // cobra e cai antes de responder
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					if reset {
						_ = conn.(*net.TCPConn).SetLinger(0)
					}
					_ = conn.Close()
				default:
					w.WriteHeader(http.StatusServiceUnavailable)
					fmt.Fprint(w, `{"error":{"code":"unavailable"}}`)
				}
			}))
			defer srv.Close()
			atlas := NewAtlas(srv.URL, "chave", time.Second)
			check(t, atlas.Charge(context.Background(), charge), payment.OutcomeApproved, "", "at_1")

			got := atlas.Charge(context.Background(), charge)
			if n := posts.Load(); n != 2 || got.Outcome != payment.OutcomeUnknown {
				t.Fatalf("resultado = %s com %d envios nesta cobrança, esperava UNKNOWN com 1", got.Outcome, n-1)
			}
		})
	}
}

func TestAtlasUnreadableSuccessIsAccepted(t *testing.T) {
	for body, want := range map[string]bool{`{"id":`: true, `{}`: true, `{"id":"at_1","status":"outro"}`: true} {
		for _, status := range []int{200, 202} {
			if got := reply(t, status, body).Charge(context.Background(), charge); got.Outcome != payment.OutcomeUnknown || got.Accepted != want {
				t.Errorf("status %d, corpo %s = %+v, esperava UNKNOWN com indício de cobrança", status, body, got)
			}
		}
	}
	if got := reply(t, 503, `<html>`).Charge(context.Background(), charge); got.Accepted {
		t.Error("um 503 não é indício de cobrança")
	}
}
