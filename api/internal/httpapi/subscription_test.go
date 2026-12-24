package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"desafio/api/internal/subscription"
)

const subscriptionBody = `{"amount":1050,"currency":"USD","cardToken":"tok_ok","customerRef":"cli_123","intervalDays":30}`

type stubRenewals struct {
	until time.Time
	err   error
}

func (s *stubRenewals) RunRenewals(_ context.Context, until time.Time) (int, error) {
	s.until = until
	return 3, s.err
}

func TestSubscriptionRoutes(t *testing.T) {
	api := newAPI(t)
	created := do(api, "POST", "/v1/subscriptions", "k", subscriptionBody)
	if created.Code != http.StatusCreated {
		t.Fatalf("status = %d: %s", created.Code, created.Body)
	}
	body := created.Body.String()
	id := strings.Split(strings.SplitN(body, `"id":"`, 2)[1], `"`)[0]
	for _, want := range []string{`"id":"sub_`, `"status":"ACTIVE"`, `"nextChargeAt":"`, `"paymentIds":[]`, `"intervalDays":30`} {
		if !strings.Contains(body, want) {
			t.Errorf("resposta sem %s: %s", want, body)
		}
	}
	if strings.Contains(body, "tok_ok") || strings.Contains(body, "cli_123") {
		t.Errorf("resposta com dado do cliente: %s", body)
	}
	if again := do(api, "POST", "/v1/subscriptions", "k", subscriptionBody); again.Code != http.StatusCreated || again.Body.String() != body {
		t.Errorf("repetição = %d %s", again.Code, again.Body)
	}
	if got := do(api, "GET", "/v1/subscriptions/"+id, "", ""); got.Code != http.StatusOK || got.Body.String() != body {
		t.Errorf("GET = %d %s", got.Code, got.Body)
	}
	for name, tc := range map[string]struct {
		key, body string
		code      int
	}{
		"outro corpo":        {"k", strings.Replace(subscriptionBody, "30", "31", 1), http.StatusConflict},
		"sem chave":          {"", subscriptionBody, http.StatusBadRequest},
		"intervalo zero":     {"k2", strings.Replace(subscriptionBody, "30", "0", 1), http.StatusBadRequest},
		"intervalo enorme":   {"k2", strings.Replace(subscriptionBody, "30", "3651", 1), http.StatusBadRequest},
		"sem intervalo":      {"k2", validBody, http.StatusBadRequest},
		"valor zero":         {"k2", strings.Replace(subscriptionBody, "1050", "0", 1), http.StatusBadRequest},
		"campo desconhecido": {"k2", strings.Replace(subscriptionBody, "{", `{"x":1,`, 1), http.StatusBadRequest},
	} {
		if rec := do(api, "POST", "/v1/subscriptions", tc.key, tc.body); rec.Code != tc.code {
			t.Errorf("%s: status = %d, esperava %d: %s", name, rec.Code, tc.code, rec.Body)
		}
	}
	for _, missing := range []string{"sub_X", "pay_X", "sub_" + strings.Repeat("x", 300)} {
		if rec := do(api, "GET", "/v1/subscriptions/"+missing, "", ""); rec.Code != http.StatusNotFound {
			t.Errorf("%s: status = %d", missing, rec.Code)
		}
	}
}

func TestPastDueHasNoNextCharge(t *testing.T) {
	out := toSubscriptionResponse(subscription.Subscription{Status: subscription.StatusPastDue, Charges: []subscription.Charge{{PaymentID: "pay_1"}, {PaymentID: "pay_2"}}})
	if out.NextChargeAt != nil || strings.Join(out.PaymentIDs, ",") != "pay_1,pay_2" {
		t.Fatalf("resposta = %+v", out)
	}
}

func TestRunRenewalsRoute(t *testing.T) {
	const path, body = "/internal/run-renewals", `{"now":"2027-01-15T12:00:00Z"}`
	if rec := do(NewRouter(quiet, Services{}), "POST", path, "", body); rec.Code != http.StatusNotFound {
		t.Fatalf("rota desligada respondeu %d", rec.Code)
	}
	stub := &stubRenewals{}
	api := NewRouter(quiet, Services{Renewals: stub})
	if rec := do(api, "POST", path, "", body); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"processed":3`) {
		t.Fatalf("resposta = %d %s", rec.Code, rec.Body)
	}
	if want := time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC); !stub.until.Equal(want) {
		t.Errorf("until = %v", stub.until)
	}
	if rec := do(api, "POST", path, "", `{"now":"amanhã"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("data inválida = %d", rec.Code)
	}
	// Sem data, a regra recusa antes de chegar ao banco.
	real := NewRouter(quiet, Services{Renewals: subscription.NewProcessor(nil, nil, nil, quiet)})
	if rec := do(real, "POST", path, "", `{}`); rec.Code != http.StatusBadRequest {
		t.Errorf("sem data = %d", rec.Code)
	}
	stub.err = errors.New("detalhe interno")
	if rec := do(api, "POST", path, "", body); rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "detalhe") {
		t.Errorf("falha = %d %s", rec.Code, rec.Body)
	}
}
