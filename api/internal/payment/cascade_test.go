package payment_test

import (
	"context"
	"errors"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"desafio/api/internal/gateway"
	"desafio/api/internal/payment"
	"desafio/api/internal/repository"
	"desafio/api/internal/work"
)

func newBoreal(t *testing.T) *gateway.Boreal {
	t.Helper()
	if os.Getenv("BOREAL_URL") == "" {
		t.Skip("precisa do simulador: docker compose run --rm testes")
	}
	return gateway.NewBoreal(os.Getenv("BOREAL_URL"), os.Getenv("BOREAL_KEY"), testTimeout)
}

// run processa como um worker que chega offset depois de agora.
func run(ctx context.Context, repo payment.ProcessRepository, cascade payment.Cascade, id string, offset time.Duration) error {
	proc := payment.NewProcessor(repo, cascade, nil, quiet)
	proc.SetClock(func() time.Time { return time.Now().Add(offset) })
	return proc.Process(ctx, id)
}

// trail resume as tentativas: "atlas DECLINED do_not_honor".
func trail(p payment.Payment) []string {
	var out []string
	for _, a := range p.Attempts {
		step := a.Gateway + " " + string(a.Status)
		if a.DeclineCode != "" {
			step += " " + a.DeclineCode
		}
		out = append(out, step)
	}
	return out
}

func expectTrail(ctx context.Context, t *testing.T, repo *repository.Payments, p payment.Payment, status payment.Status, charges int, want ...string) {
	t.Helper()
	got, err := repo.Get(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != status || !slices.Equal(trail(got), want) {
		t.Fatalf("pagamento = %s %q, esperava %s %q", got.Status, trail(got), status, want)
	}
	if n := charged(t, p); n != charges {
		t.Fatalf("%d cobranças no simulador, esperava %d", n, charges)
	}
}

func TestCascadeRules(t *testing.T) {
	const (
		approvedAtlas  = "atlas CAPTURED"
		approvedBoreal = "boreal CAPTURED"
	)
	cases := map[string]struct {
		reversed bool
		card     string
		status   payment.Status
		charges  int
		trail    []string
	}{
		"aprovado":                    {false, "tok_ok", payment.StatusCaptured, 1, []string{approvedAtlas}},
		"saldo insuficiente":          {false, "tok_sem_saldo", payment.StatusDeclined, 0, []string{"atlas DECLINED insufficient_funds"}},
		"cartão roubado":              {false, "tok_roubado", payment.StatusDeclined, 0, []string{"atlas DECLINED stolen_card"}},
		"do not honor no primeiro":    {false, "tok_recusa_atlas", payment.StatusCaptured, 1, []string{"atlas DECLINED do_not_honor", approvedBoreal}},
		"do not honor nos dois":       {false, "tok_recusa_geral", payment.StatusDeclined, 0, []string{"atlas DECLINED do_not_honor", "boreal DECLINED do_not_honor"}},
		"primeiro fora do ar":         {false, "tok_atlas_fora", payment.StatusCaptured, 1, []string{"atlas FAILED", approvedBoreal}},
		"ordem trocada":               {true, "tok_recusa_atlas", payment.StatusCaptured, 1, []string{approvedBoreal}},
		"ordem trocada, roubado":      {true, "tok_roubado", payment.StatusDeclined, 0, []string{"boreal DECLINED stolen_card"}},
		"ordem trocada, recusa geral": {true, "tok_recusa_geral", payment.StatusDeclined, 0, []string{"boreal DECLINED do_not_honor", "atlas DECLINED do_not_honor"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cascade := payment.Cascade{newAtlas(t), newBoreal(t)}
			if tc.reversed {
				slices.Reverse(cascade)
			}
			ctx, repo, p := newPayment(t, tc.card)
			// A segunda vez é a mesma mensagem entregue de novo, muito depois.
			for _, offset := range []time.Duration{0, time.Hour} {
				if err := run(ctx, repo, cascade, p.ID, offset); err != nil {
					t.Fatal(err)
				}
				expectTrail(ctx, t, repo, p, tc.status, tc.charges, tc.trail...)
			}
		})
	}
}

func TestCascadeSimultaneousWorkersChargeOnce(t *testing.T) {
	t.Parallel()
	cascade := payment.Cascade{newAtlas(t), newBoreal(t)}
	ctx, repo, p := newPayment(t, "tok_recusa_atlas")
	begin := make(chan struct{})
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-begin
			if err := run(ctx, repo, cascade, p.ID, 0); err != nil {
				t.Error(err)
			}
		}()
	}
	close(begin)
	wg.Wait()
	expectTrail(ctx, t, repo, p, payment.StatusCaptured, 1, "atlas DECLINED do_not_honor", "boreal CAPTURED")
}

// O Boreal cobrou, não respondeu e não avisa: só a consulta descobre.
func TestBorealTimeoutIsResolvedByLookup(t *testing.T) {
	t.Parallel()
	cascade := payment.Cascade{newAtlas(t), newBoreal(t)}
	ctx, repo, p := newPayment(t, "tok_timeout_boreal")
	if err := run(ctx, repo, cascade, p.ID, 0); err != nil {
		t.Fatal(err)
	}
	expectTrail(ctx, t, repo, p, payment.StatusUnknown, 1, "atlas DECLINED do_not_honor", "boreal UNKNOWN")
	if err := run(ctx, repo, cascade, p.ID, time.Hour); err != nil {
		t.Fatal(err)
	}
	expectTrail(ctx, t, repo, p, payment.StatusCaptured, 1, "atlas DECLINED do_not_honor", "boreal CAPTURED")
}

// O Atlas em dúvida nunca passa para o Boreal, por mais que demore.
func TestUnknownNeverReachesNextGateway(t *testing.T) {
	t.Parallel()
	ctx, repo, p := newPayment(t, "tok_ok")
	first := &scriptedGateway{charge: payment.OutcomeUnknown, lookup: payment.OutcomeUnknown}
	second := &scriptedGateway{name: "boreal", charge: payment.OutcomeApproved, repeats: true}
	for _, offset := range []time.Duration{0, time.Minute, time.Hour, 24 * time.Hour} {
		if err := run(ctx, repo, payment.Cascade{first, second}, p.ID, offset); err != nil {
			t.Fatal(err)
		}
		// Consulta vazia e reenvio também sem resposta.
		first.lookup = payment.OutcomeNotFound
	}
	if second.charges != 0 {
		t.Fatalf("%d cobranças no segundo gateway com o primeiro em dúvida", second.charges)
	}
	first.lookup = payment.OutcomePending
	if err := run(ctx, repo, payment.Cascade{first, second}, p.ID, 48*time.Hour); err != nil {
		t.Fatal(err)
	}
	if second.charges != 0 {
		t.Fatal("cobrou no segundo gateway com o primeiro pendente")
	}
}

func TestCrashDuringCascade(t *testing.T) {
	const declined = "atlas DECLINED do_not_honor"
	t.Run("depois de cobrar no Boreal", func(t *testing.T) {
		t.Parallel()
		cascade := payment.Cascade{newAtlas(t), newBoreal(t)}
		ctx, repo, p := newPayment(t, "tok_recusa_atlas")
		if err := run(ctx, crashingRepository{repo}, cascade, p.ID, 0); !errors.Is(err, errCrash) {
			t.Fatal(err)
		}
		expectTrail(ctx, t, repo, p, payment.StatusProcessing, 1, declined, "boreal SENDING")
		if err := run(ctx, repo, cascade, p.ID, time.Minute); err != nil {
			t.Fatal(err)
		}
		expectTrail(ctx, t, repo, p, payment.StatusCaptured, 1, declined, "boreal CAPTURED")
	})
	t.Run("antes de cobrar no Boreal", func(t *testing.T) {
		t.Parallel()
		atlas, boreal := newAtlas(t), newBoreal(t)
		ctx, repo, p := newPayment(t, "tok_recusa_atlas")
		if err := run(ctx, crashingRepository{repo}, payment.Cascade{atlas, deadGateway{boreal}}, p.ID, 0); !errors.Is(err, errCrash) {
			t.Fatal(err)
		}
		cascade := payment.Cascade{atlas, boreal}
		// Cedo demais para reenviar: o pedido poderia estar a caminho.
		if err := run(ctx, repo, cascade, p.ID, time.Minute); err != nil {
			t.Fatal(err)
		}
		expectTrail(ctx, t, repo, p, payment.StatusUnknown, 0, declined, "boreal UNKNOWN")
		if err := run(ctx, repo, cascade, p.ID, 5*time.Minute); err != nil {
			t.Fatal(err)
		}
		expectTrail(ctx, t, repo, p, payment.StatusCaptured, 1, declined, "boreal CAPTURED")
	})
	t.Run("ao trocar de gateway", func(t *testing.T) {
		t.Parallel()
		cascade := payment.Cascade{newAtlas(t), newBoreal(t)}
		ctx, repo, p := newPayment(t, "tok_recusa_atlas")
		if err := run(ctx, switchCrash{repo}, cascade, p.ID, 0); !errors.Is(err, errCrash) {
			t.Fatal(err)
		}
		expectTrail(ctx, t, repo, p, payment.StatusProcessing, 0, "atlas SENDING")
		if err := run(ctx, repo, cascade, p.ID, time.Minute); err != nil {
			t.Fatal(err)
		}
		expectTrail(ctx, t, repo, p, payment.StatusCaptured, 1, declined, "boreal CAPTURED")
	})
}

// switchCrash morre ao gravar a troca de gateway.
type switchCrash struct{ *repository.Payments }

func (r switchCrash) StartAttempt(ctx context.Context, l work.Lease, previous *payment.Attempt, a payment.Attempt) error {
	if previous != nil {
		return errCrash
	}
	return r.Payments.StartAttempt(ctx, l, previous, a)
}

// slowRepository demora mais que a posse para gravar a tentativa.
type slowRepository struct {
	*repository.Payments
	freeze func()
}

func (r slowRepository) StartAttempt(ctx context.Context, l work.Lease, previous *payment.Attempt, a payment.Attempt) error {
	defer r.freeze()
	return r.Payments.StartAttempt(ctx, l, previous, a)
}

func TestWorkerWithExpiredLeaseDoesNotSend(t *testing.T) {
	t.Parallel()
	ctx, repo, p := newPayment(t, "tok_ok")
	g := &scriptedGateway{name: "boreal", repeats: true, charge: payment.OutcomeApproved, reference: "bo_1"}
	now := time.Now()
	proc := payment.NewProcessor(slowRepository{repo, func() { now = now.Add(time.Minute) }}, payment.Cascade{g}, nil, quiet)
	proc.SetClock(func() time.Time { return now })
	if err := proc.Process(ctx, p.ID); !errors.Is(err, work.ErrLeaseLost) {
		t.Fatalf("erro = %v, esperava ErrLeaseLost", err)
	}
	if g.charges != 0 {
		t.Fatal("cobrou depois de perder a posse")
	}
}

func TestNonIdempotentGatewayIsNotResentWithoutCertainty(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		accepted bool
		offset   time.Duration
		charges  int
	}{
		"cedo demais":         {false, time.Minute, 1},
		"depois do prazo":     {false, time.Hour, 2},
		"indício de cobrança": {true, time.Hour, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, repo, p := newPayment(t, "tok_ok")
			g := &scriptedGateway{name: "boreal", repeats: true, charge: payment.OutcomeUnknown, accepted: tc.accepted, lookup: payment.OutcomeNotFound}
			for _, offset := range []time.Duration{0, tc.offset} {
				if err := run(ctx, repo, payment.Cascade{g}, p.ID, offset); err != nil {
					t.Fatal(err)
				}
			}
			if g.charges != tc.charges {
				t.Fatalf("%d envios, esperava %d", g.charges, tc.charges)
			}
		})
	}
}

// Um sucesso ilegível no primeiro gateway não pode virar cobrança no segundo,
// mesmo que a consulta venha vazia e o reenvio seja recusado.
func TestAcceptedChargeNeverReachesNextGateway(t *testing.T) {
	t.Parallel()
	ctx, repo, p := newPayment(t, "tok_ok")
	first := &scriptedGateway{charge: payment.OutcomeUnknown, accepted: true}
	second := &scriptedGateway{name: "boreal", charge: payment.OutcomeApproved}
	cascade := payment.Cascade{first, second}
	if err := run(ctx, repo, cascade, p.ID, 0); err != nil {
		t.Fatal(err)
	}
	first.charge, first.accepted, first.lookup = payment.OutcomeNotProcessed, false, payment.OutcomeNotFound
	for _, offset := range []time.Duration{time.Hour, 24 * time.Hour} {
		if err := run(ctx, repo, cascade, p.ID, offset); err != nil {
			t.Fatal(err)
		}
	}
	got, err := repo.Get(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	expectUnknown(t, got)
	if second.charges != 0 {
		t.Fatal("cobrou no segundo gateway apesar do indício no primeiro")
	}
}

// Um terceiro gateway só precisa entrar na lista.
func TestThirdGateway(t *testing.T) {
	t.Parallel()
	ctx, repo, p := newPayment(t, "tok_ok")
	cascade := payment.Cascade{
		&scriptedGateway{name: "a", charge: payment.OutcomeNotProcessed},
		&scriptedGateway{name: "b", charge: payment.OutcomeDeclined, code: payment.DeclineDoNotHonor},
		&scriptedGateway{name: "c", charge: payment.OutcomeApproved, reference: "c_1"},
	}
	if err := run(ctx, repo, cascade, p.ID, 0); err != nil {
		t.Fatal(err)
	}
	got, err := repo.Get(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a FAILED", "b DECLINED do_not_honor", "c CAPTURED"}; got.Status != payment.StatusCaptured || !slices.Equal(trail(got), want) {
		t.Fatalf("pagamento = %s %q, esperava CAPTURED %q", got.Status, trail(got), want)
	}
}
