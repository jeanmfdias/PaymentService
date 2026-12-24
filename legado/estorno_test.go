package legado

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

type memory struct {
	payment   Payment
	processed map[string]bool
}

func (m *memory) GetPayment(context.Context, string) (Payment, error) { return m.payment, nil }
func (m *memory) SavePayment(_ context.Context, p Payment) error      { m.payment = p; return nil }
func (m *memory) MarkProcessed(_ context.Context, id string) (bool, error) {
	if m.processed[id] {
		return false, nil
	}
	m.processed[id] = true
	return true, nil
}

func TestEstornoTotal(t *testing.T) {
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("transactionid") != "bo_1" || r.FormValue("amount") != "10.00" {
			t.Errorf("pedido inesperado: %v", r.Form)
		}
		_, _ = w.Write([]byte("response=1&responsetext=SUCCESS&transactionid=bo_re_2"))
	}))
	defer gateway.Close()

	store := &memory{processed: map[string]bool{}, payment: Payment{
		ID: "pay_1", Captured: 1000,
		Attempts: []Attempt{{Ordinal: 1, Kind: "SALE", Status: "CAPTURED", ProviderReference: "bo_1", Amount: 1000}},
	}}
	w := &Worker{Store: store, GatewayURL: gateway.URL}
	if err := w.handle(context.Background(), Message{Body: `{"id":"cmd_1","paymentId":"pay_1","amount":10.00}`}); err != nil {
		t.Fatal(err)
	}
	if store.payment.Refunded != 1000 {
		t.Fatalf("estornado %d", store.payment.Refunded)
	}
}

// Sintoma 1, situação A: depois de um estorno parcial, o próximo estorno deve
// apontar para a venda, e não para o estorno anterior.
func TestSegundoEstornoUsaTransacaoDaVenda(t *testing.T) {
	var got string
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.FormValue("transactionid")
		_, _ = w.Write([]byte("response=1&responsetext=SUCCESS&transactionid=bo_re_3"))
	}))
	defer gateway.Close()

	store := &memory{processed: map[string]bool{}, payment: Payment{
		ID: "pay_1", Captured: 5000, Refunded: 1000,
		Attempts: []Attempt{
			{Ordinal: 1, Kind: "SALE", Status: "CAPTURED", ProviderReference: "bo_1", Amount: 5000},
			{Ordinal: 2, Kind: "REFUND", Status: "CAPTURED", ProviderReference: "bo_re_2", Amount: 1000},
		},
	}}
	w := &Worker{Store: store, GatewayURL: gateway.URL}
	if err := w.handle(context.Background(), Message{Body: `{"id":"cmd_2","paymentId":"pay_1","amount":40.00}`}); err != nil {
		t.Fatal(err)
	}
	if got != "bo_1" {
		t.Errorf("estornou a transação %q, esperava a venda %q", got, "bo_1")
	}
	if store.payment.Refunded != 5000 {
		t.Errorf("estornado %d, esperava 5000", store.payment.Refunded)
	}
}

// Sintoma 1, situação B: response=3 significa que o gateway não processou.
// O worker deve devolver erro e não registrar o estorno.
func TestErroDoGatewayNaoRegistraEstorno(t *testing.T) {
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("response=3&response_code=300&responsetext=Transaction+not+found&transactionid="))
	}))
	defer gateway.Close()

	store := &memory{processed: map[string]bool{}, payment: Payment{
		ID: "pay_1", Captured: 1000,
		Attempts: []Attempt{{Ordinal: 1, Kind: "SALE", Status: "CAPTURED", ProviderReference: "bo_1", Amount: 1000}},
	}}
	w := &Worker{Store: store, GatewayURL: gateway.URL}
	if err := w.handle(context.Background(), Message{Body: `{"id":"cmd_1","paymentId":"pay_1","amount":10.00}`}); err == nil {
		t.Error("esperava erro quando o gateway responde response=3")
	}
	if store.payment.Refunded != 0 {
		t.Errorf("estornado %d, esperava 0", store.payment.Refunded)
	}
	if len(store.payment.Attempts) != 1 {
		t.Errorf("registrou %d tentativas, esperava só a venda", len(store.payment.Attempts))
	}
}

// Só response=1 é aprovação. Uma resposta vazia ou fora do contrato não pode
// ser registrada como estorno feito.
func TestRespostaForaDoContratoNaoRegistraEstorno(t *testing.T) {
	for name, body := range map[string]string{
		"vazia":          "",
		"pagina de erro": "<html>502 Bad Gateway</html>",
	} {
		t.Run(name, func(t *testing.T) {
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			defer gateway.Close()

			store := &memory{processed: map[string]bool{}, payment: Payment{
				ID: "pay_1", Captured: 1000,
				Attempts: []Attempt{{Ordinal: 1, Kind: "SALE", Status: "CAPTURED", ProviderReference: "bo_1", Amount: 1000}},
			}}
			w := &Worker{Store: store, GatewayURL: gateway.URL}
			if err := w.handle(context.Background(), Message{Body: `{"id":"cmd_1","paymentId":"pay_1","amount":10.00}`}); err == nil {
				t.Error("esperava erro para resposta fora do contrato")
			}
			if store.payment.Refunded != 0 || len(store.payment.Attempts) != 1 {
				t.Errorf("registrou estorno sem confirmação: %+v", store.payment)
			}
		})
	}
}

// Só uma venda capturada pode ser estornada.
func TestSettledAttemptIgnoraVendaRecusada(t *testing.T) {
	captured := Attempt{Ordinal: 1, Kind: "SALE", Status: "CAPTURED", ProviderReference: "bo_1"}
	declined := Attempt{Ordinal: 2, Kind: "SALE", Status: "DECLINED", ProviderReference: "bo_2"}

	if got := settledAttempt([]Attempt{captured, declined}); got == nil || got.ProviderReference != "bo_1" {
		t.Errorf("escolheu %+v, esperava bo_1", got)
	}
	if got := settledAttempt([]Attempt{declined}); got != nil {
		t.Errorf("escolheu %+v, esperava nenhuma", got)
	}
}
