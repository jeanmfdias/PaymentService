package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"desafio/api/internal/infra"
	"desafio/api/internal/localstacktest"
	"desafio/api/internal/payment"
	"desafio/api/internal/refund"
	"desafio/api/internal/repository"
	"desafio/api/internal/subscription"
	"desafio/api/internal/webhook"
)

var quiet = slog.New(slog.DiscardHandler)

func newRouter(t *testing.T, db *dynamodb.Client, table string) http.Handler {
	t.Helper()
	verifiers, err := webhook.NewVerifiers(map[string]string{"atlas": "segredo_a", "boreal": "segredo_b"})
	if err != nil {
		t.Fatal(err)
	}
	refunds := repository.NewRefunds(db, table)
	payments := payment.NewService(repository.NewPayments(db, table), nopPublisher{}, quiet)
	return NewRouter(quiet, Services{
		Payments:      payments,
		Refunds:       refund.NewService(refunds, payments, nopPublisher{}, quiet),
		Subscriptions: subscription.NewService(repository.NewSubscriptions(db, table), nopPublisher{}, quiet),
		Webhooks:      webhook.NewService(verifiers, payments, refund.NewLedger(refunds, quiet), quiet),
	})
}

// silent é um gateway que cobra e nunca responde.
type silent struct {
	payment.Gateway
	name string
}

func (g silent) Name() string { return g.name }
func (silent) Charge(context.Context, payment.ChargeRequest) payment.ChargeResult {
	return payment.ChargeResult{Outcome: payment.OutcomeUnknown}
}

// newUnknownPayment devolve a API e um pagamento de 1050 em dúvida no gateway.
func newUnknownPayment(t *testing.T, gateway string) (http.Handler, string) {
	t.Helper()
	ctx, cfg := localstacktest.Config(t)
	db := dynamodb.NewFromConfig(cfg)
	table := localstacktest.TableName(t, db)
	if err := infra.EnsureTable(ctx, db, table); err != nil {
		t.Fatal(err)
	}
	api := newRouter(t, db, table)
	id := createdID(t, do(api, "POST", "/v1/payments", "k", validBody))
	if err := payment.NewProcessor(repository.NewPayments(db, table), payment.Cascade{silent{name: gateway}}, nil, quiet).Process(ctx, id); err != nil {
		t.Fatal(err)
	}
	return api, id
}

func sign(secret, payload string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	return hex.EncodeToString(mac.Sum(nil))
}

func send(api http.Handler, gateway, secret, body string) int {
	req := httptest.NewRequest("POST", "/webhooks/"+gateway, strings.NewReader(body))
	if gateway == "atlas" {
		now := fmt.Sprint(time.Now().Unix())
		req.Header.Set("Atlas-Signature", "t="+now+",v1="+sign(secret, now+"."+body))
	} else {
		req.Header.Set("X-Boreal-Signature", sign(secret, body))
	}
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, req)
	return rec.Code
}

func event(id, kind, paymentID, extra string) string {
	return fmt.Sprintf(`{"id":%q,"type":%q,"charge_id":"ch_1","attempt_id":"att_%s_1","amount":1050,"currency":"USD"%s}`,
		id, kind, strings.TrimPrefix(paymentID, "pay_"), extra)
}

func expectPayment(t *testing.T, api http.Handler, id, status string, refunded int64) {
	t.Helper()
	var got struct {
		Status         string
		RefundedAmount int64
	}
	if err := json.Unmarshal(do(api, "GET", "/v1/payments/"+id, "", "").Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Status != status || got.RefundedAmount != refunded {
		t.Fatalf("pagamento = %+v, esperava %s com %d", got, status, refunded)
	}
}

func TestWebhookEffects(t *testing.T) {
	for gateway, secret := range map[string]string{"atlas": "segredo_a", "boreal": "segredo_b"} {
		t.Run(gateway, func(t *testing.T) {
			t.Parallel()
			api, id := newUnknownPayment(t, gateway)
			expectPayment(t, api, id, "UNKNOWN", 0)

			charged := event("evt_1", "charge.succeeded", id, "")
			for name, code := range map[string]int{
				"segredo errado":         send(api, gateway, "outro", charged),
				"segredo do outro":       send(api, gateway, map[string]string{"atlas": "segredo_b", "boreal": "segredo_a"}[gateway], charged),
				"sem assinatura":         do(api, "POST", "/webhooks/"+gateway, "", charged).Code,
				"ilegível, não assinado": do(api, "POST", "/webhooks/"+gateway, "", "{").Code,
			} {
				if code != http.StatusUnauthorized {
					t.Errorf("%s: %d, esperava 401", name, code)
				}
			}
			expectPayment(t, api, id, "UNKNOWN", 0)

			// O estorno no painel chega antes do aviso da cobrança: confirma os dois.
			panel := event("evt_2", "refund.succeeded", id, `,"refund_id":"re_1","refund_amount":50`)
			for _, body := range []string{panel, panel, charged, charged, panel} {
				if code := send(api, gateway, secret, body); code != http.StatusOK {
					t.Fatalf("webhook = %d, esperava 200", code)
				}
				expectPayment(t, api, id, "PARTIALLY_REFUNDED", 50)
			}
			// Estorno de outra cobrança da mesma tentativa: não é do saldo deste.
			other := strings.Replace(event("evt_8", "refund.succeeded", id, `,"refund_id":"re_8","refund_amount":70`), "ch_1", "ch_2", 1)
			if code := send(api, gateway, secret, other); code != http.StatusOK {
				t.Fatal(code)
			}
			expectPayment(t, api, id, "PARTIALLY_REFUNDED", 50)
			if code := send(api, gateway, secret, event("evt_3", "refund.succeeded", id, `,"refund_id":"re_2","refund_amount":1000`)); code != http.StatusOK {
				t.Fatal(code)
			}
			expectPayment(t, api, id, "REFUNDED", 1050)

			for body, want := range map[string]int{
				"{": 400, "{}": 400,
				event("evt_4", "refund.succeeded", id, ""):       400,
				event("evt_5", "tipo.novo", id, ""):              200,
				event("evt_6", "charge.succeeded", "pay_X", ""):  200,
				event("evt_7", "charge.failed", id, `,"code":1`): 200,
			} {
				if code := send(api, gateway, secret, body); code != want {
					t.Errorf("%s = %d, esperava %d", body, code, want)
				}
			}
			expectPayment(t, api, id, "REFUNDED", 1050)
		})
	}
	api := newAPI(t)
	if code := send(api, "outro", "segredo_b", "{}"); code != http.StatusNotFound {
		t.Fatalf("gateway desconhecido = %d, esperava 404", code)
	}
}

func TestRefundRoutes(t *testing.T) {
	api, id := newUnknownPayment(t, "atlas")
	path := "/v1/payments/" + id + "/refunds"
	if rec := do(api, "POST", path, "k", `{"amount":500}`); rec.Code != http.StatusConflict {
		t.Fatalf("pagamento em dúvida = %d, esperava 409", rec.Code)
	}
	if code := send(api, "atlas", "segredo_a", event("evt_1", "charge.succeeded", id, "")); code != http.StatusOK {
		t.Fatal(code)
	}

	rec := do(api, "POST", path, "k", `{"amount":500}`)
	var created struct{ ID, Status string }
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if want := `{"id":"` + created.ID + `","status":"PROCESSING"}`; rec.Code != http.StatusAccepted ||
		strings.TrimSpace(rec.Body.String()) != want || !strings.HasPrefix(created.ID, "ref_") {
		t.Fatalf("POST = %d %s", rec.Code, rec.Body)
	}
	if again := do(api, "POST", path, "k", `{ "amount": 500 }`); again.Body.String() != rec.Body.String() {
		t.Fatalf("repetição = %d %s", again.Code, again.Body)
	}
	got := do(api, "GET", "/v1/refunds/"+created.ID, "", "")
	if want := `{"id":"` + created.ID + `","paymentId":"` + id + `","status":"PROCESSING","amount":500}`; got.Code != 200 || strings.TrimSpace(got.Body.String()) != want {
		t.Fatalf("GET = %d %s", got.Code, got.Body)
	}

	for name, tc := range map[string]struct {
		path, key, body string
		want            int
	}{
		"outro valor, mesma chave": {path, "k", `{"amount":501}`, 409},
		"acima do saldo":           {path, "k2", `{"amount":551}`, 422},
		"sem chave":                {path, "", `{"amount":1}`, 400},
		"zero":                     {path, "k3", `{"amount":0}`, 400},
		"negativo":                 {path, "k3", `{"amount":-1}`, 400},
		"fração":                   {path, "k3", `{"amount":1.5}`, 400},
		"texto":                    {path, "k3", `{"amount":"1"}`, 400},
		"sem corpo":                {path, "k3", ``, 400},
		"campo a mais":             {path, "k3", `{"amount":1,"x":1}`, 400},
		"pagamento inexistente":    {"/v1/payments/pay_X/refunds", "k3", `{"amount":1}`, 404},
	} {
		if rec := do(api, "POST", tc.path, tc.key, tc.body); rec.Code != tc.want {
			t.Errorf("%s = %d, esperava %d: %s", name, rec.Code, tc.want, rec.Body)
		}
	}
	for _, unknown := range []string{"ref_X_Y", "ref_X", "ref_", id, strings.Repeat("r", 3000)} {
		if rec := do(api, "GET", "/v1/refunds/"+unknown, "", ""); rec.Code != http.StatusNotFound {
			t.Errorf("GET %.20s = %d, esperava 404", unknown, rec.Code)
		}
	}
}
