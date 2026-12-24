package gateway

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"desafio/api/internal/payment"
)

func borealReply(t *testing.T, status int, body string) *Boreal {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return NewBoreal(srv.URL, "chave", time.Second)
}

type borealCase struct {
	status          int
	body            string
	outcome         payment.Outcome
	code, reference string
	accepted        bool
}

func (tc borealCase) check(t *testing.T, got payment.ChargeResult) {
	t.Helper()
	check(t, got, tc.outcome, tc.code, tc.reference)
	if got.Accepted != tc.accepted {
		t.Fatalf("Accepted = %v, esperava %v", got.Accepted, tc.accepted)
	}
}

func TestBorealChargeOutcomes(t *testing.T) {
	for name, tc := range map[string]borealCase{
		"aprovado":            {200, "response=1&response_code=100&transactionid=bo_1", payment.OutcomeApproved, "", "bo_1", false},
		"saldo insuficiente":  {200, "response=2&response_code=202&transactionid=bo_1", payment.OutcomeDeclined, "insufficient_funds", "bo_1", false},
		"cartão roubado":      {200, "response=2&response_code=252&transactionid=bo_1", payment.OutcomeDeclined, "stolen_card", "bo_1", false},
		"do not honor":        {200, "response=2&response_code=201&transactionid=bo_1", payment.OutcomeDeclined, "do_not_honor", "bo_1", false},
		"recusa desconhecida": {200, "response=2&response_code=299&transactionid=bo_1", payment.OutcomeDeclined, "boreal_299", "bo_1", false},
		"não processado":      {200, "response=3&response_code=300&responsetext=Invalid", payment.OutcomeNotProcessed, "", "", false},
		"aprovado sem id":     {200, "response=1&response_code=100", payment.OutcomeUnknown, "", "", true},
		"sem response":        {200, "<html>", payment.OutcomeUnknown, "", "", false},
		"corpo vazio":         {200, "", payment.OutcomeUnknown, "", "", false},
		"erro do proxy":       {502, "response=3", payment.OutcomeUnknown, "", "", false},
		"proxy fora do ar":    {503, "", payment.OutcomeUnknown, "", "", false},
	} {
		t.Run(name, func(t *testing.T) {
			tc.check(t, borealReply(t, tc.status, tc.body).Charge(context.Background(), charge))
		})
	}
}

func TestBorealLookupOutcomes(t *testing.T) {
	for name, tc := range map[string]borealCase{
		"aprovado":              {200, "count=1&response=1&response_code=100&transactionid=bo_1", payment.OutcomeApproved, "", "bo_1", false},
		"recusado":              {200, "count=1&response=2&response_code=201&transactionid=bo_1", payment.OutcomeDeclined, "do_not_honor", "bo_1", false},
		"não existe":            {200, "count=0", payment.OutcomeNotFound, "", "", false},
		"chave inválida":        {200, "response=3&response_code=300", payment.OutcomeUnknown, "", "", false},
		"ilegível":              {200, "<html>", payment.OutcomeUnknown, "", "", false},
		"fora do ar":            {503, "count=0", payment.OutcomeUnknown, "", "", false},
		"duas, última recusada": {200, "count=2&response=2&response_code=201&transactionid=bo_2", payment.OutcomeUnknown, "", "", true},
	} {
		t.Run(name, func(t *testing.T) {
			tc.check(t, borealReply(t, tc.status, tc.body).Lookup(context.Background(), "att_1"))
		})
	}
}

func TestBorealTimeoutAndTruncatedReplyAreUnknown(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("orderid") == "att_1" {
			<-release
			return
		}
		w.Header().Set("Content-Length", "500")
		fmt.Fprint(w, "response=3&response_code=300")
	}))
	defer srv.Close()
	defer close(release)
	boreal := NewBoreal(srv.URL, "chave", 100*time.Millisecond)
	check(t, boreal.Charge(context.Background(), charge), payment.OutcomeUnknown, "", "")
	check(t, boreal.Lookup(context.Background(), "att_1"), payment.OutcomeUnknown, "", "")
	truncated := charge
	truncated.AttemptID = "att_2"
	check(t, boreal.Charge(context.Background(), truncated), payment.OutcomeUnknown, "", "")
}

func TestBorealRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		want := "amount=10.50&card_token=tok_ok&currency=USD&orderid=att_1&security_key=chave&type=sale"
		if got := r.PostForm.Encode(); r.URL.Path != "/boreal/transact" || got != want {
			t.Errorf("pedido = %s %s, esperava %s", r.URL.Path, got, want)
		}
		fmt.Fprint(w, "response=1&transactionid=bo_1")
	}))
	defer srv.Close()
	check(t, NewBoreal(srv.URL, "chave", time.Second).Charge(context.Background(), charge), payment.OutcomeApproved, "", "bo_1")
}

func TestDecimal(t *testing.T) {
	for cents, want := range map[int64]string{1: "0.01", 10: "0.10", 100: "1.00", 1050: "10.50", 99_999_999_999_999: "999999999999.99"} {
		if got := decimal(cents); got != want {
			t.Errorf("decimal(%d) = %s, esperava %s", cents, got, want)
		}
	}
}
