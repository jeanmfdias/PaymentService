package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"desafio/api/internal/infra"
	"desafio/api/internal/localstacktest"
	"desafio/api/internal/payment"
	"desafio/api/internal/repository"
)

const validBody = `{"amount":1050,"currency":"USD","cardToken":"tok_ok","customerRef":"cli_123"}`

type nopPublisher struct{}

func (nopPublisher) Publish(context.Context, payment.Due) error { return nil }

// newAPI monta a API completa sobre o DynamoDB do LocalStack.
func newAPI(t *testing.T) http.Handler {
	t.Helper()
	ctx, cfg := localstacktest.Config(t)
	db := dynamodb.NewFromConfig(cfg)
	table := localstacktest.TableName(t, db)
	if err := infra.EnsureTable(ctx, db, table); err != nil {
		t.Fatal(err)
	}
	return NewRouter(slog.New(slog.DiscardHandler), payment.NewService(repository.NewPayments(db, table), nopPublisher{}, slog.New(slog.DiscardHandler)))
}

func do(api http.Handler, method, path, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, req)
	return rec
}

func createdID(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, esperava 202: %s", rec.Code, rec.Body)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	id, _ := out["id"].(string)
	if len(out) != 2 || !strings.HasPrefix(id, "pay_") || out["status"] != "PROCESSING" {
		t.Fatalf("resposta fora do contrato: %s", rec.Body)
	}
	return id
}

func TestCreateAndGetPayment(t *testing.T) {
	api := newAPI(t)
	id := createdID(t, do(api, "POST", "/v1/payments", "k", validBody))

	rec := do(api, "GET", "/v1/payments/"+id, "", "")
	want := `{"id":"` + id + `","status":"PROCESSING","amount":1050,"currency":"USD","refundedAmount":0,"attempts":[]}`
	if got := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusOK || got != want {
		t.Fatalf("GET = %d %s\nesperava 200 %s", rec.Code, got, want)
	}
}

func TestIdempotencyOverHTTP(t *testing.T) {
	api := newAPI(t)
	id := createdID(t, do(api, "POST", "/v1/payments", "k", validBody))

	reordered := `{ "customerRef": "cli_123", "cardToken": "tok_ok", "currency": "USD", "amount": 1050 }`
	if again := createdID(t, do(api, "POST", "/v1/payments", "k", reordered)); again != id {
		t.Fatalf("repetição criou %s, esperava %s", again, id)
	}
	if other := createdID(t, do(api, "POST", "/v1/payments", "k2", validBody)); other == id {
		t.Fatal("outra chave devolveu o mesmo pagamento")
	}

	rec := do(api, "POST", "/v1/payments", "k", strings.Replace(validBody, "1050", "9999", 1))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, esperava 409", rec.Code)
	}
	if got := do(api, "GET", "/v1/payments/"+id, "", ""); !strings.Contains(got.Body.String(), `"amount":1050`) {
		t.Fatalf("o conflito alterou o pagamento original: %s", got.Body)
	}
}

func TestSimultaneousPostsReturnSamePayment(t *testing.T) {
	api := newAPI(t)
	responses := make([]*httptest.ResponseRecorder, 30)
	var wg sync.WaitGroup
	for i := range responses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			responses[i] = do(api, "POST", "/v1/payments", "k", validBody)
		}()
	}
	wg.Wait()
	first := createdID(t, responses[0])
	for _, rec := range responses {
		if id := createdID(t, rec); id != first {
			t.Fatalf("ids diferentes para a mesma chave: %s e %s", id, first)
		}
	}
}

func TestGetUnknownPayment(t *testing.T) {
	api := newAPI(t)
	for _, id := range []string{"pay_nao_existe", "outro", "pay_" + strings.Repeat("x", 3000)} {
		if rec := do(api, "GET", "/v1/payments/"+id, "", ""); rec.Code != http.StatusNotFound {
			t.Errorf("GET %.20s = %d, esperava 404", id, rec.Code)
		}
	}
}

// O serviço tem repositório nil: um pedido inválido que passasse daria panic.
func TestCreateRejectsBadRequests(t *testing.T) {
	api := NewRouter(slog.New(slog.DiscardHandler), payment.NewService(nil, nil, nil))
	cases := map[string]struct{ key, body string }{
		"sem Idempotency-Key": {"", validBody},
		"corpo vazio":         {"k", ""},
		"JSON quebrado":       {"k", `{"amount":`},
		"dois objetos":        {"k", validBody + validBody},
		"amount decimal":      {"k", strings.Replace(validBody, "1050", "10.50", 1)},
		"amount texto":        {"k", strings.Replace(validBody, "1050", `"1050"`, 1)},
		"amount zero":         {"k", strings.Replace(validBody, "1050", "0", 1)},
		"campo desconhecido":  {"k", strings.Replace(validBody, `{`, `{"ammount":1,`, 1)},
		"campo repetido":      {"k", strings.Replace(validBody, `{`, `{"amount":7,`, 1)},
		"repetido em caixa":   {"k", strings.Replace(validBody, `}`, `,"AMOUNT":7}`, 1)},
		"texto fora de UTF-8": {"k", strings.Replace(validBody, "cli_123", "cli_\xe9", 1)},
		"substituto isolado":  {"k", strings.Replace(validBody, "cli_123", `cli_\ud800`, 1)},
		"substituto trocado":  {"k", strings.Replace(validBody, "cli_123", `cli_\udc00\ud800`, 1)},
		"substituto e letra":  {"k", strings.Replace(validBody, "cli_123", `cli_\ud83dA`, 1)},
		"chave em latin-1":    {"jos\xe9", validBody},
		"cardToken em branco": {"k", strings.Replace(validBody, "tok_ok", "  ", 1)},
		"moeda não suportada": {"k", strings.Replace(validBody, "USD", "JPY", 1)},
		"corpo grande demais": {"k", strings.Replace(validBody, "cli_123", strings.Repeat("x", maxBodyBytes), 1)},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rec := do(api, "POST", "/v1/payments", tc.key, tc.body)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"error"`) {
				t.Fatalf("POST = %d %s, esperava 400 com erro", rec.Code, rec.Body)
			}
		})
	}
}

type stubService struct {
	payment payment.Payment
	err     error
}

func (s stubService) Create(context.Context, string, payment.CreateInput) (payment.Payment, error) {
	return s.payment, s.err
}
func (s stubService) Get(context.Context, string) (payment.Payment, error) { return s.payment, s.err }

func TestGetAttemptsContract(t *testing.T) {
	api := NewRouter(slog.New(slog.DiscardHandler), stubService{payment: payment.Payment{
		ID: "pay_1", Status: payment.StatusCaptured, Amount: 1050, Currency: "USD", CardToken: "tok_secreto",
		Attempts: []payment.Attempt{
			{ID: "att_1", Gateway: "atlas", Status: "DECLINED", DeclineCode: "do_not_honor", ProviderReference: "at_000001"},
			{ID: "att_2", Gateway: "boreal", Status: "CAPTURED", ProviderReference: "bo_000002"},
		},
	}})
	want := `{"id":"pay_1","status":"CAPTURED","amount":1050,"currency":"USD","refundedAmount":0,"attempts":[` +
		`{"id":"att_1","gateway":"atlas","status":"DECLINED","declineCode":"do_not_honor","providerReference":"at_000001"},` +
		`{"id":"att_2","gateway":"boreal","status":"CAPTURED","declineCode":null,"providerReference":"bo_000002"}]}`
	if got := strings.TrimSpace(do(api, "GET", "/v1/payments/pay_1", "", "").Body.String()); got != want {
		t.Fatalf("GET = %s\nesperava %s", got, want)
	}
}

func TestInternalErrorIsHiddenAndLogged(t *testing.T) {
	var logs bytes.Buffer
	api := NewRouter(slog.New(slog.NewJSONHandler(&logs, nil)), stubService{err: errors.New("detalhe interno")})
	rec := do(api, "POST", "/v1/payments", "k", validBody)
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "detalhe interno") {
		t.Fatalf("POST = %d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(logs.String(), "detalhe interno") || strings.Contains(logs.String(), "tok_ok") {
		t.Fatalf("log deveria ter o erro e não ter o cartão: %s", logs.String())
	}
}

// Escapes válidos não podem ser confundidos com os malformados.
func TestCreateAcceptsValidEscapes(t *testing.T) {
	api := NewRouter(slog.New(slog.DiscardHandler), stubService{payment: payment.Payment{ID: "pay_1", Status: payment.StatusProcessing}})
	for _, ref := range []string{"José 😀", `\ud83d\ude00`, `Jos\u00e9`, `\\ud800`, `\"\u005c`} {
		if rec := do(api, "POST", "/v1/payments", "k", strings.Replace(validBody, "cli_123", ref, 1)); rec.Code != http.StatusAccepted {
			t.Errorf("customerRef %s = %d %s, esperava 202", ref, rec.Code, rec.Body)
		}
	}
}
