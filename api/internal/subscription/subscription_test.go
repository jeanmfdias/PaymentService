package subscription_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"desafio/api/internal/idempotency"
	"desafio/api/internal/infra"
	"desafio/api/internal/localstacktest"
	"desafio/api/internal/payment"
	"desafio/api/internal/refund"
	"desafio/api/internal/repository"
	"desafio/api/internal/subscription"
	"desafio/api/internal/work"
)

const day = 24 * time.Hour

var input = subscription.CreateInput{
	CreateInput:  payment.CreateInput{Amount: 1050, Currency: "USD", CardToken: "tok_segredo", CustomerRef: "cli_segredo"},
	IntervalDays: 30,
}

// bank responde a cada cobrança com o próximo resultado do roteiro, e repete o
// último.
type bank struct {
	payment.Gateway
	mu      sync.Mutex
	script  []payment.ChargeResult
	charges []string // attemptId de cada cobrança pedida
}

func (b *bank) Name() string     { return "banco" }
func (b *bank) Idempotent() bool { return true }
func (b *bank) Lookup(context.Context, string) payment.ChargeResult {
	return payment.ChargeResult{Outcome: payment.OutcomeNotFound}
}
func (b *bank) Charge(_ context.Context, req payment.ChargeRequest) payment.ChargeResult {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.charges = append(b.charges, req.AttemptID)
	r := b.script[0]
	if len(b.script) > 1 {
		b.script = b.script[1:]
	}
	if r.Outcome == payment.OutcomeApproved {
		r.Reference = "ch_" + req.AttemptID
	}
	return r
}

var (
	approved = payment.ChargeResult{Outcome: payment.OutcomeApproved}
	noFunds  = payment.ChargeResult{Outcome: payment.OutcomeDeclined, DeclineCode: payment.DeclineInsufficientFunds}
	dnh      = payment.ChargeResult{Outcome: payment.OutcomeDeclined, DeclineCode: payment.DeclineDoNotHonor}
	stolen   = payment.ChargeResult{Outcome: payment.OutcomeDeclined, DeclineCode: payment.DeclineStolenCard}
	down     = payment.ChargeResult{Outcome: payment.OutcomeNotProcessed}
	unknown  = payment.ChargeResult{Outcome: payment.OutcomeUnknown}
)

type world struct {
	t        *testing.T
	ctx      context.Context
	repo     *repository.Subscriptions
	payRepo  *repository.Payments
	service  *subscription.Service
	payments *payment.Service
	charger  *payment.Processor
	renewer  *subscription.Processor
	bank     *bank
	logs     *bytes.Buffer

	mu     sync.Mutex
	queued []string
	lost   bool // a fila perde o que for publicado
}

func (w *world) Publish(_ context.Context, d work.Due) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.lost {
		return errors.New("fila fora do ar")
	}
	w.queued = append(w.queued, d.ID)
	return nil
}

func newWorld(t *testing.T, script ...payment.ChargeResult) *world {
	t.Helper()
	t.Parallel()
	ctx, cfg := localstacktest.Config(t)
	db := dynamodb.NewFromConfig(cfg)
	table := localstacktest.TableName(t, db)
	if err := infra.EnsureTable(ctx, db, table); err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, ctx: ctx, bank: &bank{script: script}, logs: &bytes.Buffer{},
		repo: repository.NewSubscriptions(db, table), payRepo: repository.NewPayments(db, table)}
	log := slog.New(slog.NewJSONHandler(w.logs, nil))
	w.service = subscription.NewService(w.repo, w, log)
	w.payments = payment.NewService(w.payRepo, w, log)
	w.charger = payment.NewProcessor(w.payRepo, payment.Cascade{w.bank}, w, log)
	w.renewer = subscription.NewProcessor(w.repo, w.payRepo, w, log)
	return w
}

func (w *world) check(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

// work faz o papel do worker até a fila esvaziar.
func (w *world) work() {
	w.t.Helper()
	for {
		w.mu.Lock()
		if len(w.queued) == 0 {
			w.mu.Unlock()
			return
		}
		id := w.queued[0]
		w.queued = w.queued[1:]
		w.mu.Unlock()
		if strings.HasPrefix(id, subscription.IDPrefix) {
			w.check(w.renewer.Process(w.ctx, id))
		} else {
			w.check(w.charger.Process(w.ctx, id))
		}
	}
}

func (w *world) create() subscription.Subscription {
	w.t.Helper()
	s, err := w.service.Create(w.ctx, "k", input)
	w.check(err)
	return s
}

func (w *world) run(until time.Time) {
	w.t.Helper()
	_, err := w.renewer.RunRenewals(w.ctx, until)
	w.check(err)
	w.work()
}

// expect confere o estado e quantas cobranças foram pedidas ao gateway.
func (w *world) expect(id string, status subscription.Status, next time.Time, charges int) subscription.Subscription {
	w.t.Helper()
	s, err := w.repo.Get(w.ctx, id)
	w.check(err)
	if s.Status != status || !s.NextChargeAt.Equal(next) || len(s.Charges) != charges || len(w.bank.charges) != charges {
		w.t.Fatalf("assinatura %s, próxima em %v, com %d pagamentos e %d cobranças; esperava %s, %v, %d",
			s.Status, s.NextChargeAt, len(s.Charges), len(w.bank.charges), status, next, charges)
	}
	return s
}

func TestNextCycleCountsFromDueDate(t *testing.T) {
	w := newWorld(t, approved)
	s := w.create()
	start := s.NextChargeAt
	w.expect(s.ID, subscription.StatusActive, start, 0)
	w.work()
	w.expect(s.ID, subscription.StatusActive, start.Add(30*day), 1)

	w.run(start.Add(30*day - time.Millisecond)) // ainda não venceu
	w.expect(s.ID, subscription.StatusActive, start.Add(30*day), 1)
	w.run(start.Add(35 * day)) // rodou 5 dias atrasada
	w.expect(s.ID, subscription.StatusActive, start.Add(60*day), 2)
	w.run(start.Add(35 * day)) // repetida
	w.expect(s.ID, subscription.StatusActive, start.Add(60*day), 2)
}

// Uma só chamada cobra todos os ciclos vencidos, cada um uma vez, mesmo que cada
// cobrança só termine depois dela.
func TestRunChargesEveryDueCycle(t *testing.T) {
	w := newWorld(t, approved)
	s := w.create()
	start := s.NextChargeAt
	w.run(start.Add(95 * day))
	got := w.expect(s.ID, subscription.StatusActive, start.Add(120*day), 4)
	for i, c := range got.Charges {
		if c.Cycle != i+1 || !c.DueAt.Equal(start.Add(time.Duration(i)*30*day)) {
			t.Errorf("cobrança %d = %+v", i, c)
		}
	}
}

func TestRetryCalendar(t *testing.T) {
	for name, result := range map[string]payment.ChargeResult{"sem saldo": noFunds, "do not honor": dnh, "gateways fora": down} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, result)
			s := w.create()
			start := s.NextChargeAt
			w.work()
			for i := 1; i <= 3; i++ {
				next := start.Add(time.Duration(i) * day)
				w.expect(s.ID, subscription.StatusActive, next, i)
				w.run(next.Add(-time.Millisecond))
				w.expect(s.ID, subscription.StatusActive, next, i)
				w.run(next)
			}
			w.expect(s.ID, subscription.StatusPastDue, time.Time{}, 4)
			w.run(start.Add(365 * day))
			w.expect(s.ID, subscription.StatusPastDue, time.Time{}, 4)
		})
	}
}

func TestStolenCardEndsAtOnce(t *testing.T) {
	w := newWorld(t, noFunds, stolen)
	s := w.create()
	w.work()
	w.run(s.NextChargeAt.Add(day)) // roubado também encerra em uma nova tentativa
	w.expect(s.ID, subscription.StatusPastDue, time.Time{}, 2)
	w.run(s.NextChargeAt.Add(365 * day))
	w.expect(s.ID, subscription.StatusPastDue, time.Time{}, 2)
}

// Pago na última tentativa, o ciclo seguinte ainda conta do vencimento original, e
// tem direito às próprias tentativas.
func TestRetryDoesNotMoveCycle(t *testing.T) {
	w := newWorld(t, noFunds, noFunds, noFunds, approved, noFunds, approved)
	s := w.create()
	start := s.NextChargeAt
	w.work()
	w.run(start.Add(3 * day))
	w.expect(s.ID, subscription.StatusActive, start.Add(30*day), 4)
	w.run(start.Add(30 * day))
	w.expect(s.ID, subscription.StatusActive, start.Add(31*day), 5)
	w.run(start.Add(31 * day))
	w.expect(s.ID, subscription.StatusActive, start.Add(60*day), 6)
}

// As 24 horas contam da recusa, e não do vencimento, se a cobrança rodou tarde.
func TestRetryCountsFromLateDecline(t *testing.T) {
	w := newWorld(t, approved, noFunds)
	s := w.create()
	w.work()
	late := s.NextChargeAt.Add(30*day + 5*time.Hour)
	w.run(late)
	w.expect(s.ID, subscription.StatusActive, late.Add(day), 2)
}

// Sem saber o resultado, nada de nova cobrança, nem se o calendário avançar. O que
// venceu nesse meio-tempo é cobrado quando o resultado chegar.
func TestUnknownPaymentBlocksCycle(t *testing.T) {
	w := newWorld(t, unknown)
	s := w.create()
	start := s.NextChargeAt
	w.work()
	w.run(start.Add(30 * day))
	got := w.expect(s.ID, subscription.StatusActive, start, 1)

	p, err := w.payments.Get(w.ctx, got.Charges[0].PaymentID)
	w.check(err)
	w.bank.script = []payment.ChargeResult{approved}
	_, ok, err := w.payments.ConfirmCharge(w.ctx, payment.Notice{Gateway: "banco", AttemptID: p.Attempts[0].ID, Reference: "ch_1", Amount: p.Amount, Currency: p.Currency})
	if err != nil || !ok {
		t.Fatalf("webhook: %v, %v", ok, err)
	}
	w.work()
	w.expect(s.ID, subscription.StatusActive, start.Add(60*day), 2)
}

// O ciclo é um só para vários workers, chamadas de run-renewals e mensagens
// repetidas ao mesmo tempo.
func TestSimultaneousWorkersChargeCycleOnce(t *testing.T) {
	w := newWorld(t, approved)
	s := w.create()
	start := s.NextChargeAt
	w.work()
	for cycle := 1; cycle <= 5; cycle++ {
		until := start.Add(time.Duration(cycle) * 30 * day)
		var wg sync.WaitGroup
		for i := range 20 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if i%2 == 0 {
					if _, err := w.renewer.RunRenewals(w.ctx, until); err != nil {
						t.Error(err)
					}
				} else if err := w.renewer.Process(w.ctx, s.ID); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		got, err := w.repo.Get(w.ctx, s.ID)
		w.check(err)
		id := got.Charges[len(got.Charges)-1].PaymentID
		for range 10 {
			wg.Add(2)
			go func() { defer wg.Done(); _ = w.charger.Process(w.ctx, id) }()
			go func() { defer wg.Done(); _ = w.renewer.Process(w.ctx, s.ID) }()
		}
		wg.Wait()
		w.work()
		w.expect(s.ID, subscription.StatusActive, until.Add(30*day), cycle+1)
	}
}

func TestCreateIsIdempotent(t *testing.T) {
	w := newWorld(t, approved)
	ids := make([]string, 20)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := w.service.Create(w.ctx, "k", input)
			if err != nil {
				t.Error(err)
			}
			ids[i] = s.ID
		}()
	}
	wg.Wait()
	for _, id := range ids {
		if id != ids[0] {
			t.Fatalf("a mesma chave criou %s e %s", ids[0], id)
		}
	}
	w.work()
	s := w.create() // repetição depois da cobrança: devolve o estado atual
	if s.ID != ids[0] || len(s.Charges) != 1 || len(w.bank.charges) != 1 {
		t.Fatalf("repetição = %+v, com %d cobranças", s, len(w.bank.charges))
	}
	other := input
	other.IntervalDays++
	if _, err := w.service.Create(w.ctx, "k", other); !errors.Is(err, idempotency.ErrKeyReused) {
		t.Fatalf("erro = %v, esperava ErrKeyReused", err)
	}
}

// confirmLate simula o webhook de uma cobrança que constava recusada.
func (w *world) confirmLate(paymentID string) {
	w.t.Helper()
	p, err := w.payments.Get(w.ctx, paymentID)
	w.check(err)
	_, ok, err := w.payments.ConfirmCharge(w.ctx, payment.Notice{Gateway: "banco", AttemptID: p.Attempts[0].ID, Reference: "ch_x", Amount: p.Amount, Currency: p.Currency})
	if err != nil || !ok {
		w.t.Fatalf("confirmação = %v, %v", ok, err)
	}
}

// O gateway disse que não cobrou, e depois avisa que cobrou: o ciclo está pago, e a
// nova tentativa não pode acontecer.
func TestLateApprovalCancelsRetry(t *testing.T) {
	t.Run("com o aviso", func(t *testing.T) {
		w := newWorld(t, down)
		s := w.create()
		w.work()
		got := w.expect(s.ID, subscription.StatusActive, s.NextChargeAt.Add(day), 1)
		w.confirmLate(got.Charges[0].PaymentID)
		w.work()
		w.expect(s.ID, subscription.StatusActive, s.NextChargeAt.Add(30*day), 1)
		if !strings.Contains(w.logs.String(), "aprovada depois de recusada") {
			t.Error("faltou o alerta para conferência")
		}
	})
	t.Run("aviso perdido", func(t *testing.T) {
		w := newWorld(t, down)
		s := w.create()
		w.work()
		got := w.expect(s.ID, subscription.StatusActive, s.NextChargeAt.Add(day), 1)
		w.lost = true
		w.confirmLate(got.Charges[0].PaymentID)
		w.lost = false
		w.run(s.NextChargeAt.Add(day))
		w.expect(s.ID, subscription.StatusActive, s.NextChargeAt.Add(30*day), 1)
	})
	t.Run("em PAST_DUE", func(t *testing.T) {
		w := newWorld(t, down)
		s := w.create()
		w.work()
		w.run(s.NextChargeAt.Add(3 * day))
		got := w.expect(s.ID, subscription.StatusPastDue, time.Time{}, 4)
		w.confirmLate(got.Charges[2].PaymentID)
		w.work()
		w.expect(s.ID, subscription.StatusActive, s.NextChargeAt.Add(30*day), 4)
	})
}

// sweep faz o papel do sweeper uma vez, um minuto no futuro, e diz o que achou.
func (w *world) sweep() []work.Due {
	w.t.Helper()
	due, err := w.payRepo.ListDue(w.ctx, time.Now().Add(time.Minute))
	w.check(err)
	for _, d := range due {
		w.check(w.Publish(w.ctx, d))
	}
	w.work()
	return due
}

// Em PAST_DUE não há vencimento futuro que traga a assinatura de volta. Se a API
// morrer, ou a fila falhar, logo depois de gravar a captura, e o gateway não avisar
// de novo, o ciclo pago ainda precisa ser reconhecido.
func TestPaidPastDueSurvivesLostNotice(t *testing.T) {
	w := newWorld(t, stolen)
	s := w.create()
	w.work()
	got := w.expect(s.ID, subscription.StatusPastDue, time.Time{}, 1)
	w.lost = true
	w.confirmLate(got.Charges[0].PaymentID)
	w.lost = false
	w.sweep()
	w.expect(s.ID, subscription.StatusActive, s.NextChargeAt.Add(30*day), 1)
}

// changing roda um passo entre a decisão sobre um resultado e a escrita dela, e
// morre se essa escrita passar.
type changing struct {
	*repository.Subscriptions
	do func()
}

func (c *changing) Update(ctx context.Context, s subscription.Subscription) error {
	if c.do == nil {
		return c.Subscriptions.Update(ctx, s)
	}
	do := c.do
	c.do = nil
	do()
	if err := c.Subscriptions.Update(ctx, s); err != nil {
		return err
	}
	return errCrash
}

// A aprovação que chega enquanto a recusa é gravada não pode ser apagada por ela.
func TestApprovalWhileDeclining(t *testing.T) {
	w := newWorld(t, stolen)
	s := w.create()
	w.check(w.renewer.Process(w.ctx, s.ID))
	w.queued = nil
	id := w.expectOpen(s.ID).Charges[0].PaymentID
	w.check(w.charger.Process(w.ctx, id))
	w.queued = nil
	racing := subscription.NewProcessor(&changing{w.repo, func() {
		w.lost = true
		w.confirmLate(id)
		w.lost = false
	}}, w.payRepo, w, slog.New(slog.DiscardHandler))
	if err := racing.Process(w.ctx, s.ID); err != nil && !errors.Is(err, errCrash) {
		t.Fatal(err)
	}
	w.sweep()
	w.expect(s.ID, subscription.StatusActive, s.NextChargeAt.Add(30*day), 1)
}

// A aprovação atrasada de um ciclo já fechado acorda a assinatura à toa. Ela não
// pode mudar nada, nem ficar voltando para a fila até o próximo vencimento.
func TestLateApprovalOfClosedCycle(t *testing.T) {
	w := newWorld(t, down, approved)
	s := w.create()
	w.work()
	w.run(s.NextChargeAt.Add(day))
	next := s.NextChargeAt.Add(30 * day)
	got := w.expect(s.ID, subscription.StatusActive, next, 2)
	w.confirmLate(got.Charges[0].PaymentID)
	w.work()
	w.expect(s.ID, subscription.StatusActive, next, 2)
	if due := w.sweep(); len(due) != 0 {
		t.Fatalf("ainda na fila: %+v", due)
	}
	if ids, err := w.repo.ListDue(w.ctx, next); err != nil || len(ids) != 1 {
		t.Fatalf("no próximo vencimento: %v, %v", ids, err)
	}
}

// between roda um passo entre a decisão de tentar de novo e a escrita.
type between struct {
	*repository.Subscriptions
	do func()
}

func (b *between) OpenCharge(ctx context.Context, s subscription.Subscription, c subscription.Charge, p payment.Payment, declined []string) error {
	if b.do != nil {
		b.do()
		b.do = nil
	}
	return b.Subscriptions.OpenCharge(ctx, s, c, p, declined)
}

func TestApprovalWhileOpeningRetry(t *testing.T) {
	w := newWorld(t, down)
	s := w.create()
	w.work()
	got := w.expect(s.ID, subscription.StatusActive, s.NextChargeAt.Add(day), 1)
	repo := &between{w.repo, func() { w.confirmLate(got.Charges[0].PaymentID) }}
	w.renewer = subscription.NewProcessor(repo, w.payRepo, w, slog.New(slog.DiscardHandler))
	w.run(s.NextChargeAt.Add(day))
	w.expect(s.ID, subscription.StatusActive, s.NextChargeAt.Add(30*day), 1)
}

// Com todas as publicações perdidas, o sweeper leva a assinatura até o fim. É o que
// sobra quando o processo morre entre gravar e publicar.
func TestSweeperRecoversLostMessages(t *testing.T) {
	w := newWorld(t, approved)
	w.lost = true
	s := w.create()
	start := s.NextChargeAt
	for i := range 4 {
		// Cada varredura chega depois de tudo o que estava pendente vencer.
		clock := func() time.Time { return time.Now().Add(time.Duration(i+1) * 5 * time.Minute) }
		w.renewer.SetClock(clock)
		due, err := w.payRepo.ListDue(w.ctx, clock())
		w.check(err)
		for _, d := range due {
			if ok, err := w.payRepo.PostponeDue(w.ctx, d, clock().Add(2*time.Minute)); err != nil || !ok {
				t.Fatalf("adiar %s: %v, %v", d.ID, ok, err)
			}
			w.queued = []string{d.ID}
			w.work()
		}
	}
	w.expect(s.ID, subscription.StatusActive, start.Add(30*day), 1)
}

// Quem leu a assinatura antes de outro a mudar não pode gravar por cima: reabriria
// um ciclo já resolvido.
func TestStaleWriteIsRejected(t *testing.T) {
	w := newWorld(t, approved)
	s := w.create()
	stale, err := w.repo.Get(w.ctx, s.ID)
	w.check(err)
	w.work()
	if err := w.repo.Update(w.ctx, stale); !errors.Is(err, subscription.ErrConflict) {
		t.Fatalf("erro = %v, esperava ErrConflict", err)
	}
	c := subscription.Charge{Cycle: 9, Try: 1, PaymentID: "pay_velho", DueAt: time.Now(), OpenedAt: time.Now()}
	if err := w.repo.OpenCharge(w.ctx, stale, c, payment.New(c.PaymentID, input.CreateInput, time.Now()), nil); !errors.Is(err, subscription.ErrConflict) {
		t.Fatalf("erro = %v, esperava ErrConflict", err)
	}
	if _, err := w.payments.Get(w.ctx, c.PaymentID); !errors.Is(err, payment.ErrNotFound) {
		t.Fatalf("pagamento gravado por quem perdeu a corrida: %v", err)
	}
	w.expect(s.ID, subscription.StatusActive, s.NextChargeAt.Add(30*day), 1)
}

// dying morre logo depois de gravar uma transição.
type dying struct{ *repository.Subscriptions }

var errCrash = errors.New("o processo morreu")

func (d dying) Update(ctx context.Context, s subscription.Subscription) error {
	if err := d.Subscriptions.Update(ctx, s); err != nil {
		return err
	}
	return errCrash
}

// Se o processo morrer entre fechar um ciclo e abrir o seguinte, que run-renewals
// já fez vencer, o sweeper precisa achar a assinatura agora, e não na data futura.
func TestCrashBetweenDueCycles(t *testing.T) {
	w := newWorld(t, approved)
	s := w.create()
	w.check(w.renewer.Process(w.ctx, s.ID)) // abre a primeira cobrança
	w.queued = nil
	w.run(s.NextChargeAt.Add(30 * day)) // ainda sem resultado
	got := w.expectOpen(s.ID)
	w.check(w.charger.Process(w.ctx, got.Charges[0].PaymentID))
	w.queued = nil
	if err := subscription.NewProcessor(dying{w.repo}, w.payRepo, w, slog.New(slog.DiscardHandler)).Process(w.ctx, s.ID); !errors.Is(err, errCrash) {
		t.Fatalf("erro = %v", err)
	}
	due, err := w.payRepo.ListDue(w.ctx, time.Now())
	w.check(err)
	if len(due) != 1 || due[0].ID != s.ID {
		t.Fatalf("vencidos = %+v, esperava a assinatura", due)
	}
	w.queued = []string{s.ID}
	w.work()
	w.expect(s.ID, subscription.StatusActive, s.NextChargeAt.Add(60*day), 2)
}

// expectOpen confere que há uma cobrança aberta e ainda não enviada.
func (w *world) expectOpen(id string) subscription.Subscription {
	w.t.Helper()
	s, err := w.repo.Get(w.ctx, id)
	w.check(err)
	if !s.Charging || len(s.Charges) != 1 || len(w.bank.charges) != 0 {
		w.t.Fatalf("assinatura = %+v, com %d cobranças", s, len(w.bank.charges))
	}
	return s
}

// Pagamentos parados dividem o índice com as assinaturas, e não são renovações.
func TestListDueOnlyHasSubscriptions(t *testing.T) {
	w := newWorld(t, approved)
	s := w.create()
	_, err := w.payments.Create(w.ctx, "p", input.CreateInput)
	w.check(err)
	ids, err := w.repo.ListDue(w.ctx, time.Now().Add(time.Hour))
	if err != nil || len(ids) != 1 || ids[0] != s.ID {
		t.Fatalf("vencidas = %v, %v", ids, err)
	}
}

// O id do pagamento de assinatura precisa caber no formato do id do estorno.
func TestSubscriptionPaymentCanBeRefunded(t *testing.T) {
	w := newWorld(t, approved)
	s := w.create()
	w.work()
	got := w.expect(s.ID, subscription.StatusActive, s.NextChargeAt.Add(30*day), 1)
	id := "ref_" + strings.TrimPrefix(got.Charges[0].PaymentID, "pay_") + "_ABC"
	if found, ok := refund.PaymentIDOf(id); !ok || found != got.Charges[0].PaymentID {
		t.Fatalf("pagamento do estorno = %q, %v", found, ok)
	}
}

func TestLogsHaveNoCustomerData(t *testing.T) {
	w := newWorld(t, noFunds, approved)
	s := w.create()
	w.work()
	w.run(s.NextChargeAt.Add(day))
	if out := w.logs.String(); !strings.Contains(out, s.ID) || strings.Contains(out, "segredo") {
		t.Fatalf("logs = %s", out)
	}
}
