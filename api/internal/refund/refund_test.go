package refund_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"desafio/api/internal/idempotency"
	"desafio/api/internal/infra"
	"desafio/api/internal/localstacktest"
	"desafio/api/internal/payment"
	"desafio/api/internal/refund"
	"desafio/api/internal/repository"
	"desafio/api/internal/work"
)

var quiet = slog.New(slog.DiscardHandler)

type nopPublisher struct{}

func (nopPublisher) Publish(context.Context, work.Due) error { return nil }

// approving é um gateway de cobrança que sempre aprova.
type approving struct{ payment.Gateway }

func (approving) Name() string { return "banco" }
func (approving) Charge(context.Context, payment.ChargeRequest) payment.ChargeResult {
	return payment.ChargeResult{Outcome: payment.OutcomeApproved, Reference: "ch_1"}
}

// bank é um gateway de estorno que responde o que o teste mandar.
type bank struct {
	mu         sync.Mutex
	idempotent bool
	calls      []refund.Request
	answer     func(call int, req refund.Request) refund.Result
}

func (b *bank) Name() string     { return "banco" }
func (b *bank) Idempotent() bool { return b.idempotent }
func (b *bank) Refund(_ context.Context, req refund.Request) refund.Result {
	b.mu.Lock()
	b.calls = append(b.calls, req)
	n := len(b.calls)
	b.mu.Unlock()
	return b.answer(n, req)
}

func succeed(call int, _ refund.Request) refund.Result {
	return refund.Result{Outcome: refund.OutcomeSucceeded, Reference: fmt.Sprintf("re_%d", call)}
}

func always(o refund.Outcome) func(int, refund.Request) refund.Result {
	return func(int, refund.Request) refund.Result { return refund.Result{Outcome: o} }
}

// logs guarda o que foi registrado, para conferir os alertas.
type logs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// alerted diz se há um log de erro com text sobre o estorno id.
func (l *logs) alerted(text, id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.ContainsFunc(strings.Split(l.buf.String(), "\n"), func(line string) bool {
		return strings.Contains(line, `"level":"ERROR"`) && strings.Contains(line, text) && strings.Contains(line, id)
	})
}

type world struct {
	t        *testing.T
	db       *dynamodb.Client
	table    string
	logs     *logs
	ctx      context.Context
	payments *payment.Service
	charges  *repository.Payments
	repo     *repository.Refunds
	refunds  *refund.Service
	ledger   *refund.Ledger
	bank     *bank
}

func newWorld(t *testing.T, b *bank) *world {
	t.Helper()
	t.Parallel()
	ctx, cfg := localstacktest.Config(t)
	db := dynamodb.NewFromConfig(cfg)
	table := localstacktest.TableName(t, db)
	if err := infra.EnsureTable(ctx, db, table); err != nil {
		t.Fatal(err)
	}
	repo := repository.NewRefunds(db, table)
	charges := repository.NewPayments(db, table)
	payments := payment.NewService(charges, nopPublisher{}, quiet)
	captured := &logs{}
	ledger := refund.NewLedger(repo, slog.New(slog.NewJSONHandler(captured, nil)))
	ledger.SetWait(0)
	return &world{t: t, db: db, table: table, logs: captured, ctx: ctx, charges: charges, payments: payments, repo: repo, bank: b,
		refunds: refund.NewService(repo, payments, nopPublisher{}, quiet), ledger: ledger}
}

// captured cria um pagamento já cobrado.
func (w *world) captured(key string, amount int64) string {
	w.t.Helper()
	p, err := w.payments.Create(w.ctx, key, payment.CreateInput{Amount: amount, Currency: "USD", CardToken: "tok_ok", CustomerRef: "c"})
	if err != nil {
		w.t.Fatal(err)
	}
	if err := payment.NewProcessor(w.charges, payment.Cascade{approving{}}, nil, quiet).Process(w.ctx, p.ID); err != nil {
		w.t.Fatal(err)
	}
	return p.ID
}

func (w *world) request(paymentID, key string, amount int64) refund.Refund {
	w.t.Helper()
	r, err := w.refunds.Create(w.ctx, paymentID, key, refund.CreateInput{Amount: amount})
	if err != nil {
		w.t.Fatal(err)
	}
	return r
}

func (w *world) refused(paymentID, key string, amount int64, want error) {
	w.t.Helper()
	if _, err := w.refunds.Create(w.ctx, paymentID, key, refund.CreateInput{Amount: amount}); !errors.Is(err, want) {
		w.t.Fatalf("erro = %v, esperava %v", err, want)
	}
}

// process age como um worker que chega offset depois de agora.
func (w *world) process(id string, offset time.Duration) {
	w.t.Helper()
	if err := w.processor(w.repo, offset).Process(w.ctx, id); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) processor(repo refund.ProcessRepository, offset time.Duration) *refund.Processor {
	p := refund.NewProcessor(repo, w.ledger, []refund.Gateway{w.bank}, slog.New(slog.NewJSONHandler(w.logs, nil)))
	p.SetClock(func() time.Time { return time.Now().Add(offset) })
	return p
}

func (w *world) notice(paymentID, reference string, amount int64) {
	w.t.Helper()
	if err := w.ledger.RecordNotice(w.ctx, paymentID, refund.Confirmation{Reference: reference, Amount: amount, At: time.Now()}); err != nil {
		w.t.Error(err)
	}
}

func (w *world) expect(id string, status refund.Status) {
	w.t.Helper()
	r, err := w.refunds.Get(w.ctx, id)
	if err != nil {
		w.t.Fatal(err)
	}
	if r.Status != status {
		w.t.Fatalf("estorno = %s, esperava %s", r.Status, status)
	}
	if (status == refund.StatusProcessing) == r.NextActionAt.IsZero() {
		w.t.Fatalf("estorno %s com próximo vencimento %v", r.Status, r.NextActionAt)
	}
}

func (w *world) expectPayment(id string, status payment.Status, refunded int64) {
	w.t.Helper()
	p, err := w.payments.Get(w.ctx, id)
	if err != nil {
		w.t.Fatal(err)
	}
	if p.Status != status || p.RefundedAmount != refunded {
		w.t.Fatalf("pagamento = %s com %d estornados, esperava %s com %d", p.Status, p.RefundedAmount, status, refunded)
	}
}

// expectAvailable confere o saldo livre pelo comportamento: um centavo a mais é
// recusado, e o valor exato é aceito.
func (w *world) expectAvailable(paymentID string, amount int64) {
	w.t.Helper()
	w.refused(paymentID, "acima do saldo", amount+1, refund.ErrInsufficientBalance)
	if amount > 0 {
		w.request(paymentID, "saldo exato", amount)
	}
}

func together(n int, f func(i int)) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			f(i)
		}()
	}
	close(start)
	wg.Wait()
}

func TestSimultaneousRefundsNeverExceedCaptured(t *testing.T) {
	w := newWorld(t, &bank{answer: succeed})
	id := w.captured("k", 1000)
	var mu sync.Mutex
	var accepted []string
	together(40, func(i int) {
		r, err := w.refunds.Create(w.ctx, id, fmt.Sprint(i), refund.CreateInput{Amount: 100})
		if err != nil {
			if !errors.Is(err, refund.ErrInsufficientBalance) {
				t.Error(err)
			}
			return
		}
		mu.Lock()
		accepted = append(accepted, r.ID)
		mu.Unlock()
	})
	if len(accepted) != 10 {
		t.Fatalf("%d estornos de 100 aceitos em 1000, esperava 10", len(accepted))
	}
	together(len(accepted), func(i int) {
		if err := w.processor(w.repo, 0).Process(w.ctx, accepted[i]); err != nil {
			t.Error(err)
		}
	})
	w.expectPayment(id, payment.StatusRefunded, 1000)
	if n := len(w.bank.calls); n != 10 {
		t.Fatalf("%d chamadas ao gateway, esperava 10", n)
	}
	w.refused(id, "outro", 1, refund.ErrInsufficientBalance)
}

func TestSimultaneousSameKeyCreatesOneRefund(t *testing.T) {
	w := newWorld(t, &bank{answer: succeed})
	id := w.captured("k", 1000)
	ids := make([]string, 30)
	together(len(ids), func(i int) {
		// O valor total: quem perde a corrida encontra o saldo zerado.
		r, err := w.refunds.Create(w.ctx, id, "k", refund.CreateInput{Amount: 1000})
		if err != nil {
			t.Error(err)
		}
		ids[i] = r.ID
	})
	for _, got := range ids {
		if got != ids[0] {
			t.Fatalf("ids diferentes para a mesma chave: %s e %s", got, ids[0])
		}
	}
	w.process(ids[0], 0)
	w.expectPayment(id, payment.StatusRefunded, 1000)
	if r := w.request(id, "k", 1000); r.ID != ids[0] || r.Status != refund.StatusSucceeded {
		t.Fatalf("repetição devolveu %+v", r)
	}
	w.refused(id, "k", 999, idempotency.ErrKeyReused)
	w.refused(id, "k", 1001, idempotency.ErrKeyReused)
	w.refused(w.captured("k2", 1000), "k", 1000, idempotency.ErrKeyReused)
}

func TestRefundRequestIsRefused(t *testing.T) {
	w := newWorld(t, &bank{})
	id := w.captured("k", 1000)
	w.refused(id, "k", 0, refund.ErrInvalid)
	w.refused(id, "k", -1, refund.ErrInvalid)
	w.refused(id, "", 1, idempotency.ErrInvalidKey)
	w.refused(id, "k", 1001, refund.ErrInsufficientBalance)
	w.refused("pay_nao_existe", "k", 1, payment.ErrNotFound)

	open, err := w.payments.Create(w.ctx, "aberto", payment.CreateInput{Amount: 1, Currency: "USD", CardToken: "t", CustomerRef: "c"})
	if err != nil {
		t.Fatal(err)
	}
	w.refused(open.ID, "k", 1, refund.ErrNotRefundable)
}

func TestRefusedRefundReturnsBalance(t *testing.T) {
	w := newWorld(t, &bank{answer: always(refund.OutcomeRefused)})
	id := w.captured("k", 1000)
	r := w.request(id, "a", 700)
	w.refused(id, "b", 400, refund.ErrInsufficientBalance)
	w.process(r.ID, 0)
	w.expect(r.ID, refund.StatusFailed)
	w.process(r.ID, time.Hour) // mensagem repetida: não devolve o saldo de novo
	w.expectPayment(id, payment.StatusCaptured, 0)
	w.expectAvailable(id, 1000)
}

func TestSimultaneousWorkersRefundOnce(t *testing.T) {
	w := newWorld(t, &bank{answer: succeed})
	id := w.captured("k", 1000)
	r := w.request(id, "a", 300)
	together(20, func(int) {
		if err := w.processor(w.repo, 0).Process(w.ctx, r.ID); err != nil {
			t.Error(err)
		}
	})
	if n := len(w.bank.calls); n != 1 {
		t.Fatalf("%d chamadas ao gateway, esperava 1", n)
	}
	w.expectPayment(id, payment.StatusPartiallyRefunded, 300)
}

// O aviso e a resposta falam do mesmo estorno: o saldo só pode mudar uma vez,
// em qualquer ordem e com repetição.
func TestNoticeAndResponseCountOnce(t *testing.T) {
	for name, early := range map[string]bool{"aviso antes da resposta": true, "aviso depois da resposta": false} {
		t.Run(name, func(t *testing.T) {
			b := &bank{}
			w := newWorld(t, b)
			id := w.captured("k", 1000)
			r := w.request(id, "a", 300)
			b.answer = func(call int, req refund.Request) refund.Result {
				if early {
					together(4, func(int) { w.notice(id, "re_1", 300) })
				}
				return succeed(call, req)
			}
			w.process(r.ID, 0)
			w.notice(id, "re_1", 300)
			w.expect(r.ID, refund.StatusSucceeded)
			w.expectPayment(id, payment.StatusPartiallyRefunded, 300)
			w.expectAvailable(id, 700)
		})
	}
}

func TestPanelRefundReducesBalance(t *testing.T) {
	w := newWorld(t, &bank{answer: succeed})
	id := w.captured("k", 1000)
	together(10, func(int) { w.notice(id, "re_painel", 400) })
	w.expectPayment(id, payment.StatusPartiallyRefunded, 400)
	w.notice(id, "re_painel_2", 100) // outro estorno, e não repetição
	w.expectPayment(id, payment.StatusPartiallyRefunded, 500)
	w.expectAvailable(id, 500)
}

// Um estorno do painel ainda em aberto não pode ser confundido com um nosso que
// nem foi enviado.
func TestPanelRefundDoesNotFinishUnsentRefund(t *testing.T) {
	w := newWorld(t, &bank{answer: always(refund.OutcomeRefused)})
	id := w.captured("k", 1000)
	r := w.request(id, "a", 600)
	w.notice(id, "re_painel", 600)
	w.expect(r.ID, refund.StatusProcessing)
	w.expectPayment(id, payment.StatusPartiallyRefunded, 600)
	w.process(r.ID, 0) // o gateway recusa: já não há saldo
	w.expect(r.ID, refund.StatusFailed)
	w.expectAvailable(id, 400)
}

func TestLostResponseIsResentOnlyToIdempotentGateway(t *testing.T) {
	b := &bank{idempotent: true, answer: func(call int, _ refund.Request) refund.Result {
		if call == 1 {
			return refund.Result{Outcome: refund.OutcomeUnknown}
		}
		return refund.Result{Outcome: refund.OutcomeSucceeded, Reference: "re_1"}
	}}
	w := newWorld(t, b)
	id := w.captured("k", 1000)
	r := w.request(id, "a", 300)
	w.process(r.ID, 0)
	w.expect(r.ID, refund.StatusProcessing)
	w.expectPayment(id, payment.StatusCaptured, 0)
	w.process(r.ID, time.Hour)
	w.expect(r.ID, refund.StatusSucceeded)
	w.expectPayment(id, payment.StatusPartiallyRefunded, 300)
	if len(b.calls) != 2 || b.calls[0] != b.calls[1] {
		t.Fatalf("chamadas = %+v, esperava duas iguais", b.calls)
	}
}

func TestLostResponseIsNeverResentToOtherGateway(t *testing.T) {
	w := newWorld(t, &bank{answer: always(refund.OutcomeUnknown)})
	id := w.captured("k", 1000)
	r := w.request(id, "a", 300)
	for hours := range 5 {
		w.process(r.ID, time.Duration(hours)*time.Hour)
	}
	if n := len(w.bank.calls); n != 1 {
		t.Fatalf("%d chamadas ao gateway, esperava 1", n)
	}
	w.expect(r.ID, refund.StatusProcessing)
	w.refused(id, "b", 701, refund.ErrInsufficientBalance) // o valor segue reservado
	if !w.logs.alerted("estorno sem confirmação", r.ID) {
		t.Error("sem alerta de estorno parado")
	}

	w.notice(id, "re_1", 300) // o aviso traz a resposta que faltou
	w.process(r.ID, time.Hour)
	w.expect(r.ID, refund.StatusSucceeded)
	w.expectPayment(id, payment.StatusPartiallyRefunded, 300)
	w.expectAvailable(id, 700)
}

// crashing morre depois de o gateway estornar e antes de gravar.
type crashing struct{ refund.LedgerRepository }

var errCrash = errors.New("processo morreu")

func (crashing) Confirm(context.Context, string, string, refund.Confirmation) error { return errCrash }

func TestCrashAfterRefundDoesNotRepeatIt(t *testing.T) {
	w := newWorld(t, &bank{answer: succeed})
	id := w.captured("k", 1000)
	r := w.request(id, "a", 300)
	dying := refund.NewProcessor(w.repo, refund.NewLedger(crashing{w.repo}, quiet), []refund.Gateway{w.bank}, quiet)
	if err := dying.Process(w.ctx, r.ID); !errors.Is(err, errCrash) {
		t.Fatal(err)
	}
	w.process(r.ID, time.Hour)
	if n := len(w.bank.calls); n != 1 {
		t.Fatalf("%d chamadas ao gateway, esperava 1", n)
	}
	w.notice(id, "re_1", 300)
	w.process(r.ID, time.Hour)
	w.expect(r.ID, refund.StatusSucceeded)
	w.expectPayment(id, payment.StatusPartiallyRefunded, 300)
}

// A recusa de um reenvio não prova nada sobre o envio anterior, que ainda pode
// estar a caminho.
func TestRefusedResendIsNotFinal(t *testing.T) {
	b := &bank{idempotent: true, answer: func(call int, _ refund.Request) refund.Result {
		if call == 1 {
			return refund.Result{Outcome: refund.OutcomeUnknown}
		}
		return refund.Result{Outcome: refund.OutcomeRefused}
	}}
	w := newWorld(t, b)
	r := w.request(w.captured("k", 1000), "a", 300)
	w.process(r.ID, 0)
	w.process(r.ID, time.Minute)
	w.expect(r.ID, refund.StatusProcessing)
	w.process(r.ID, time.Hour)
	w.expect(r.ID, refund.StatusFailed)
}

// O gateway garante que não processou: vale repetir, mesmo sem idempotência.
func TestNotProcessedIsRetried(t *testing.T) {
	b := &bank{answer: func(call int, _ refund.Request) refund.Result {
		if call == 1 {
			return refund.Result{Outcome: refund.OutcomeNotProcessed}
		}
		return refund.Result{Outcome: refund.OutcomeSucceeded, Reference: "re_1"}
	}}
	w := newWorld(t, b)
	r := w.request(w.captured("k", 1000), "a", 300)
	w.process(r.ID, 0)
	w.expect(r.ID, refund.StatusProcessing)
	w.process(r.ID, time.Hour)
	w.expect(r.ID, refund.StatusSucceeded)
}

// Dois estornos iguais ao mesmo tempo: os avisos não dizem de qual falam e podem
// chegar trocados. A soma tem de fechar mesmo assim.
func TestEqualRefundsWithSwappedNotices(t *testing.T) {
	b := &bank{}
	w := newWorld(t, b)
	id := w.captured("k", 1000)
	a, c := w.request(id, "a", 300), w.request(id, "c", 300)
	b.answer = func(call int, req refund.Request) refund.Result {
		if call == 1 {
			// Durante o primeiro envio, o segundo também sai, e o aviso do segundo
			// chega antes das duas respostas.
			w.process(c.ID, 0)
			return refund.Result{Outcome: refund.OutcomeSucceeded, Reference: "re_a"}
		}
		w.notice(id, "re_c", 300)
		return refund.Result{Outcome: refund.OutcomeSucceeded, Reference: "re_c"}
	}
	w.process(a.ID, 0)
	w.notice(id, "re_a", 300)
	w.notice(id, "re_c", 300)
	w.expect(a.ID, refund.StatusSucceeded)
	w.expect(c.ID, refund.StatusSucceeded)
	w.expectPayment(id, payment.StatusPartiallyRefunded, 600)
	w.expectAvailable(id, 400)
}

// O primeiro worker morreu antes de enviar. O aviso de um estorno igual, pedido
// depois, não pode dar o primeiro como feito: o cliente receberia um só.
func TestNoticeDoesNotFinishStuckRefund(t *testing.T) {
	b := &bank{answer: always(refund.OutcomeUnknown)}
	w := newWorld(t, b)
	id := w.captured("k", 1000)
	stuck, later := w.request(id, "a", 300), w.request(id, "b", 300)
	w.process(stuck.ID, 0)
	b.answer = func(int, refund.Request) refund.Result {
		w.notice(id, "re_b", 300)
		return refund.Result{Outcome: refund.OutcomeSucceeded, Reference: "re_b"}
	}
	w.process(later.ID, 0)
	w.process(stuck.ID, time.Hour) // o aviso já tem dono
	w.expect(later.ID, refund.StatusSucceeded)
	w.expect(stuck.ID, refund.StatusProcessing)
	w.expectPayment(id, payment.StatusPartiallyRefunded, 300)
	w.expectAvailable(id, 400)
}

// A resposta do primeiro se perdeu, e o segundo, igual, ainda está em andamento.
// Um aviso agora pode ser de qualquer um: o primeiro não pode ficar com ele.
func TestLostResponseWaitsForEqualRefundInFlight(t *testing.T) {
	b := &bank{}
	w := newWorld(t, b)
	id := w.captured("k", 1000)
	lost, inFlight := w.request(id, "a", 300), w.request(id, "b", 300)
	b.answer = func(call int, _ refund.Request) refund.Result {
		if call == 1 {
			return refund.Result{Outcome: refund.OutcomeUnknown}
		}
		w.notice(id, "re_b", 300)
		w.process(lost.ID, 11*time.Second)
		w.expect(lost.ID, refund.StatusProcessing)
		return refund.Result{Outcome: refund.OutcomeSucceeded, Reference: "re_b"}
	}
	w.process(lost.ID, 0)
	w.process(inFlight.ID, 0)
	w.expect(inFlight.ID, refund.StatusSucceeded)
	w.process(lost.ID, time.Hour)
	w.expect(lost.ID, refund.StatusProcessing)
	w.expectPayment(id, payment.StatusPartiallyRefunded, 300)
	w.expectAvailable(id, 400)
}

// Dois iguais sem resposta: cada aviso conclui um só.
func TestEachNoticeFinishesOneLostRefund(t *testing.T) {
	w := newWorld(t, &bank{answer: always(refund.OutcomeUnknown)})
	id := w.captured("k", 1000)
	a, b := w.request(id, "a", 300), w.request(id, "b", 300)
	w.process(a.ID, 0)
	w.process(b.ID, 0)
	w.notice(id, "re_1", 300)
	together(2, func(i int) { w.process([]string{a.ID, b.ID}[i], time.Hour) })
	w.process(a.ID, 2*time.Hour)
	w.process(b.ID, 2*time.Hour)
	done := 0
	for _, r := range []refund.Refund{a, b} {
		if got, err := w.refunds.Get(w.ctx, r.ID); err != nil {
			t.Fatal(err)
		} else if got.Status == refund.StatusSucceeded {
			done++
		}
	}
	if done != 1 {
		t.Fatalf("%d estornos concluídos por um aviso, esperava 1", done)
	}
	w.expectAvailable(id, 400)
}

// Um aviso anterior ao envio não pode ser dele.
func TestOldPanelRefundIsNotTheLostResponse(t *testing.T) {
	w := newWorld(t, &bank{answer: always(refund.OutcomeUnknown)})
	id := w.captured("k", 1000)
	w.notice(id, "re_painel", 300)
	time.Sleep(5 * time.Millisecond)
	r := w.request(id, "a", 300)
	w.process(r.ID, 0)
	w.process(r.ID, time.Hour)
	w.expect(r.ID, refund.StatusProcessing)
}

// O estorno já tinha sido concluído com um aviso que era do painel, e a resposta
// traz outro id: o dinheiro saiu duas vezes e as duas precisam ser contadas.
func TestLateResponseIsStillCounted(t *testing.T) {
	b := &bank{}
	w := newWorld(t, b)
	id := w.captured("k", 1000)
	r := w.request(id, "a", 300)
	b.answer = func(int, refund.Request) refund.Result {
		w.notice(id, "re_painel", 300)
		w.process(r.ID, time.Hour) // outro worker, com este congelado
		w.expect(r.ID, refund.StatusSucceeded)
		return refund.Result{Outcome: refund.OutcomeSucceeded, Reference: "re_1"}
	}
	w.process(r.ID, 0)
	w.expectPayment(id, payment.StatusPartiallyRefunded, 600)
	w.expectAvailable(id, 400)
}

// O aviso espera a resposta que está a caminho. Sem isso, um pedido válido seria
// recusado porque o mesmo valor contaria duas vezes por um instante.
func TestNoticeWaitsForResponse(t *testing.T) {
	b := &bank{}
	w := newWorld(t, b)
	w.ledger.SetWait(5 * time.Second)
	id := w.captured("k", 1000)
	r := w.request(id, "a", 500)
	noticed := make(chan struct{})
	b.answer = func(int, refund.Request) refund.Result {
		go func() { defer close(noticed); w.notice(id, "re_1", 500) }()
		time.Sleep(300 * time.Millisecond)
		w.request(id, "b", 500) // cabe no saldo, com o aviso já recebido
		return refund.Result{Outcome: refund.OutcomeSucceeded, Reference: "re_1"}
	}
	w.process(r.ID, 0)
	<-noticed
	w.expect(r.ID, refund.StatusSucceeded)
	w.expectPayment(id, payment.StatusPartiallyRefunded, 500)
}

// O aviso antecipa a consulta de quem espera por ele.
func TestNoticeHastensLostRefund(t *testing.T) {
	w := newWorld(t, &bank{answer: always(refund.OutcomeUnknown)})
	id := w.captured("k", 1000)
	r := w.request(id, "a", 300)
	w.process(r.ID, 0)
	w.notice(id, "re_1", 300)
	if due, err := w.repo.ListDue(w.ctx, time.Now()); err != nil || len(due) != 1 || due[0].ID != r.ID {
		t.Fatalf("vencidos = %+v, %v, esperava %s", due, err, r.ID)
	}
}

// slowMark congela o worker antes de gravar o envio, até outro assumir.
type slowMark struct {
	*repository.Refunds
	meanwhile func()
}

func (r slowMark) MarkSent(ctx context.Context, l work.Lease, sent refund.Refund) error {
	r.meanwhile()
	return r.Refunds.MarkSent(ctx, l, sent)
}

func TestFrozenWorkerDoesNotSendRefundAgain(t *testing.T) {
	w := newWorld(t, &bank{answer: always(refund.OutcomeUnknown)})
	r := w.request(w.captured("k", 1000), "a", 300)
	frozen := slowMark{w.repo, func() { w.process(r.ID, time.Minute) }}
	if err := w.processor(frozen, 0).Process(w.ctx, r.ID); !errors.Is(err, work.ErrLeaseLost) {
		t.Fatalf("erro = %v, esperava ErrLeaseLost", err)
	}
	if n := len(w.bank.calls); n != 1 {
		t.Fatalf("%d chamadas ao gateway, esperava 1", n)
	}
}

// O aviso do primeiro chega com os dois em andamento, e o gateway não faz o
// segundo. Dar o segundo como feito esconderia que o cliente recebeu só um.
func TestEqualRefundNotProcessedIsNotSucceeded(t *testing.T) {
	for name, tc := range map[string]struct {
		idempotent bool
		second     refund.Outcome
		final      refund.Status // do segundo, uma hora depois
		refunded   int64
	}{
		"idempotente, não processado":    {true, refund.OutcomeNotProcessed, refund.StatusSucceeded, 600},
		"idempotente, sem resposta":      {true, refund.OutcomeUnknown, refund.StatusSucceeded, 600},
		"sem idempotência, recusado":     {false, refund.OutcomeRefused, refund.StatusFailed, 300},
		"sem idempotência, sem resposta": {false, refund.OutcomeUnknown, refund.StatusProcessing, 300},
	} {
		t.Run(name, func(t *testing.T) {
			b := &bank{idempotent: tc.idempotent}
			w := newWorld(t, b)
			id := w.captured("k", 1000)
			first, second := w.request(id, "a", 300), w.request(id, "b", 300)
			b.answer = func(call int, _ refund.Request) refund.Result {
				switch call {
				case 1:
					time.Sleep(5 * time.Millisecond) // o segundo é enviado depois
					w.process(second.ID, 0)
					return refund.Result{Outcome: refund.OutcomeSucceeded, Reference: "re_a"}
				case 2:
					w.notice(id, "re_a", 300)
					return refund.Result{Outcome: tc.second}
				}
				return refund.Result{Outcome: refund.OutcomeSucceeded, Reference: "re_b"}
			}
			w.process(first.ID, 0)
			w.expect(first.ID, refund.StatusSucceeded)
			if tc.second != refund.OutcomeRefused {
				w.expect(second.ID, refund.StatusProcessing)
			}
			w.expectPayment(id, payment.StatusPartiallyRefunded, 300)
			w.process(second.ID, time.Hour)
			w.expect(second.ID, tc.final)
			w.expectPayment(id, payment.StatusPartiallyRefunded, tc.refunded)
			reserved := int64(0)
			if tc.final == refund.StatusProcessing {
				reserved = 300
			}
			w.expectAvailable(id, 1000-tc.refunded-reserved)
		})
	}
}

// Os relógios da API e do worker podem divergir. Quem é anterior ao envio não pode
// depender da hora que cada um marca.
func TestLostResponseDoesNotDependOnClocks(t *testing.T) {
	for name, skew := range map[string]time.Duration{"worker adiantado": 5 * time.Second, "worker atrasado": -5 * time.Second} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, &bank{answer: always(refund.OutcomeUnknown)})
			id := w.captured("k", 1000)
			w.notice(id, "re_painel", 300) // antes do envio: nunca pode ser dele
			r := w.request(id, "a", 300)
			w.process(r.ID, skew)
			w.process(r.ID, time.Hour)
			w.expect(r.ID, refund.StatusProcessing)

			w.notice(id, "re_1", 300) // depois do envio
			w.process(r.ID, 2*time.Hour)
			w.expect(r.ID, refund.StatusSucceeded)
			w.expectPayment(id, payment.StatusPartiallyRefunded, 600)
			w.expectAvailable(id, 400)
		})
	}
}

// Sem nenhum aviso anterior, a lista gravada é vazia, e a hora também não conta.
func TestEmptyNoticeListDoesNotDependOnClocks(t *testing.T) {
	w := newWorld(t, &bank{answer: always(refund.OutcomeUnknown)})
	id := w.captured("k", 1000)
	r := w.request(id, "a", 300)
	w.process(r.ID, 5*time.Second)
	w.notice(id, "re_1", 300)
	w.process(r.ID, time.Hour)
	w.expect(r.ID, refund.StatusSucceeded)
}

// Um estorno enviado por uma versão que não gravava a lista só pode comparar horas.
func TestRefundSentWithoutNoticeList(t *testing.T) {
	w := newWorld(t, &bank{answer: always(refund.OutcomeUnknown)})
	id := w.captured("k", 1000)
	w.notice(id, "re_painel", 300)
	time.Sleep(5 * time.Millisecond)
	r := w.request(id, "a", 300)
	w.process(r.ID, 0)
	if _, err := w.db.UpdateItem(w.ctx, &dynamodb.UpdateItemInput{
		TableName: &w.table, UpdateExpression: aws.String("REMOVE KnownNotices"),
		Key: map[string]types.AttributeValue{
			"PK": &types.AttributeValueMemberS{Value: "PAY#" + id}, "SK": &types.AttributeValueMemberS{Value: "REF#" + r.ID},
		},
	}); err != nil {
		t.Fatal(err)
	}
	w.process(r.ID, time.Hour)
	w.expect(r.ID, refund.StatusProcessing)
	w.notice(id, "re_1", 300)
	w.process(r.ID, 2*time.Hour)
	w.expect(r.ID, refund.StatusSucceeded)
}

// Estornos iguais, todos feitos e avisados, com as respostas perdidas. Em qualquer
// ordem de avisos, de ids e de consultas, nenhum pode ficar sem o seu.
func TestEveryLostRefundFindsANotice(t *testing.T) {
	for seed := range 20 {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rnd := rand.New(rand.NewPCG(1, uint64(seed)))
			w := newWorld(t, &bank{answer: always(refund.OutcomeUnknown)})
			id := w.captured("k", 2000) // folga para o valor que conta em dobro até concluir
			var ids, late []string
			for i := range 4 {
				r := w.request(id, fmt.Sprint(i), 200)
				ids = append(ids, r.ID)
				w.process(r.ID, 0)
				late = append(late, fmt.Sprintf("re_%c", 'a'+rnd.IntN(26))+fmt.Sprint(i))
				rnd.Shuffle(len(late), func(a, b int) { late[a], late[b] = late[b], late[a] })
				for len(late) > 0 && rnd.IntN(3) > 0 {
					w.notice(id, late[0], 200)
					late = late[1:]
				}
			}
			for _, reference := range late {
				w.notice(id, reference, 200)
			}
			for hour := 1; hour <= 2; hour++ {
				rnd.Shuffle(len(ids), func(a, b int) { ids[a], ids[b] = ids[b], ids[a] })
				for _, r := range ids {
					w.process(r, time.Duration(hour)*time.Hour)
				}
			}
			for _, r := range ids {
				w.expect(r, refund.StatusSucceeded)
			}
			w.expectPayment(id, payment.StatusPartiallyRefunded, 800)
			w.expectAvailable(id, 1200)
		})
	}
}

// Um aviso que o outro estorno já conhecia ao ser enviado não pode ser dele: não é
// preciso esperar que ele termine.
func TestInFlightRefundDoesNotBlockOlderNotice(t *testing.T) {
	b := &bank{}
	w := newWorld(t, b)
	id := w.captured("k", 1000)
	lost, inFlight := w.request(id, "a", 300), w.request(id, "b", 300)
	b.answer = func(call int, _ refund.Request) refund.Result {
		if call == 2 {
			w.process(lost.ID, 11*time.Second)
			w.expect(lost.ID, refund.StatusSucceeded)
		}
		return refund.Result{Outcome: refund.OutcomeUnknown}
	}
	w.process(lost.ID, 0)
	w.notice(id, "re_a", 300)
	w.process(inFlight.ID, 0)
}

// Um aviso de outro valor não é a resposta que faltou.
func TestNoticeOfOtherAmountIsNotTheLostResponse(t *testing.T) {
	w := newWorld(t, &bank{answer: always(refund.OutcomeUnknown)})
	id := w.captured("k", 1000)
	r := w.request(id, "a", 300)
	w.process(r.ID, 0)
	w.notice(id, "re_painel", 100)
	w.process(r.ID, time.Hour)
	w.expect(r.ID, refund.StatusProcessing)
	w.expectAvailable(id, 600)
}

// O gateway responde com um estorno que já tinha sido atribuído a outro pedido. A
// resposta é a prova: este conclui e devolve a reserva, em vez de falhar sem fim.
func TestResponseWinsOverWrongOwner(t *testing.T) {
	b := &bank{idempotent: true, answer: func(int, refund.Request) refund.Result {
		return refund.Result{Outcome: refund.OutcomeSucceeded, Reference: "re_1"}
	}}
	w := newWorld(t, b)
	id := w.captured("k", 1000)
	right, wrong := w.request(id, "a", 300), w.request(id, "b", 300)
	if err := w.repo.Confirm(w.ctx, id, wrong.ID, refund.Confirmation{Reference: "re_1", Amount: 300, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	w.process(right.ID, 0)
	w.expect(right.ID, refund.StatusSucceeded)
	if !w.logs.alerted("atribuído a dois pedidos", right.ID) {
		t.Error("sem alerta: um dos dois estornos pode não ter saído")
	}
	w.expectPayment(id, payment.StatusPartiallyRefunded, 300)
	w.expectAvailable(id, 700)
}

// Um estorno não publicado volta pelo índice, como um pagamento.
func TestForgottenRefundIsDue(t *testing.T) {
	w := newWorld(t, &bank{})
	r := w.request(w.captured("k", 1000), "a", 300)
	due, err := w.repo.ListDue(w.ctx, r.NextActionAt)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 || due[0] != (work.Due{ID: r.ID, At: r.NextActionAt}) {
		t.Fatalf("vencidos = %+v, esperava %s", due, r.ID)
	}
	if ok, err := w.repo.PostponeDue(w.ctx, due[0], r.NextActionAt.Add(time.Hour)); err != nil || !ok {
		t.Fatalf("adiar = %v, %v", ok, err)
	}
}
