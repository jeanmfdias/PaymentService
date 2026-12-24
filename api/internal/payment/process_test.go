package payment_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"desafio/api/internal/gateway"
	"desafio/api/internal/payment"
	"desafio/api/internal/repository"
	"desafio/api/internal/work"
)

// Menor que os 5 s de produção, para os testes de timeout não demorarem.
const testTimeout = 500 * time.Millisecond

func newAtlas(t *testing.T) *gateway.Atlas {
	t.Helper()
	if os.Getenv("ATLAS_URL") == "" {
		t.Skip("precisa do simulador: docker compose run --rm testes")
	}
	return gateway.NewAtlas(os.Getenv("ATLAS_URL"), os.Getenv("ATLAS_KEY"), testTimeout)
}

// newPayment grava um pagamento pronto para ser cobrado.
func newPayment(t *testing.T, card string) (context.Context, *repository.Payments, payment.Payment) {
	t.Helper()
	ctx, _, repo := newRepository(t)
	in := input
	in.CardToken = card
	p, err := payment.NewService(repo, &recorder{}, quiet).Create(ctx, "k", in)
	if err != nil {
		t.Fatal(err)
	}
	return ctx, repo, p
}

// processLater processa como um worker que chega depois de a posse vencer.
func processLater(ctx context.Context, repo payment.ProcessRepository, g payment.Gateway, id string) error {
	proc := payment.NewProcessor(repo, payment.Cascade{g}, nil, quiet)
	proc.SetClock(func() time.Time { return time.Now().Add(time.Minute) })
	return proc.Process(ctx, id)
}

type bankCharge struct {
	AttemptID string `json:"attemptId"`
	Status    string `json:"status"`
	Amount    int64  `json:"amount"`
}

// charged confere no simulador, que é a verdade, quantas vezes o pagamento foi
// cobrado.
func charged(t *testing.T, p payment.Payment) int {
	t.Helper()
	res, err := http.Get(os.Getenv("ATLAS_URL") + "/_admin/charges")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var all []bankCharge
	if err := json.NewDecoder(res.Body).Decode(&all); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, c := range all {
		if strings.HasPrefix(c.AttemptID, "att_"+p.ID[len("pay_"):]+"_") && c.Status != "failed" {
			if c.Amount != p.Amount {
				t.Fatalf("cobrou %d, esperava %d", c.Amount, p.Amount)
			}
			n++
		}
	}
	return n
}

func expect(ctx context.Context, t *testing.T, repo *repository.Payments, p payment.Payment, status payment.Status, attempt payment.AttemptStatus, charges int) payment.Attempt {
	t.Helper()
	got, err := repo.Get(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != status || len(got.Attempts) != 1 || got.Attempts[0].Status != attempt {
		t.Fatalf("pagamento = %s com tentativas %+v, esperava %s com uma %s", got.Status, got.Attempts, status, attempt)
	}
	final := status == payment.StatusCaptured || status == payment.StatusDeclined
	if final != got.NextActionAt.IsZero() {
		t.Fatalf("status %s com próximo vencimento %v", got.Status, got.NextActionAt)
	}
	// A hora do resultado decide quando uma assinatura tenta de novo.
	if final == got.ConcludedAt.IsZero() {
		t.Fatalf("status %s concluído em %v", got.Status, got.ConcludedAt)
	}
	if n := charged(t, p); n != charges {
		t.Fatalf("%d cobranças no simulador, esperava %d", n, charges)
	}
	return got.Attempts[0]
}

func TestProcessResults(t *testing.T) {
	cases := map[string]struct {
		status  payment.Status
		attempt payment.AttemptStatus
		code    string
		charges int
	}{
		"tok_ok":           {payment.StatusCaptured, payment.AttemptCaptured, "", 1},
		"tok_sem_saldo":    {payment.StatusDeclined, payment.AttemptDeclined, "insufficient_funds", 0},
		"tok_roubado":      {payment.StatusDeclined, payment.AttemptDeclined, "stolen_card", 0},
		"tok_recusa_atlas": {payment.StatusDeclined, payment.AttemptDeclined, "do_not_honor", 0},
		"tok_atlas_fora":   {payment.StatusDeclined, payment.AttemptFailed, "", 0},
	}
	for card, tc := range cases {
		t.Run(card, func(t *testing.T) {
			t.Parallel()
			atlas := newAtlas(t)
			ctx, repo, p := newPayment(t, card)
			if err := payment.NewProcessor(repo, payment.Cascade{atlas}, nil, quiet).Process(ctx, p.ID); err != nil {
				t.Fatal(err)
			}
			a := expect(ctx, t, repo, p, tc.status, tc.attempt, tc.charges)
			if a.DeclineCode != tc.code {
				t.Fatalf("declineCode = %q, esperava %q", a.DeclineCode, tc.code)
			}

			// A mesma mensagem, muito depois: concluído não é cobrado de novo.
			if err := processLater(ctx, repo, atlas, p.ID); err != nil {
				t.Fatal(err)
			}
			expect(ctx, t, repo, p, tc.status, tc.attempt, tc.charges)
		})
	}
}

func TestSimultaneousWorkersChargeOnce(t *testing.T) {
	t.Parallel()
	atlas := newAtlas(t)
	ctx, repo, p := newPayment(t, "tok_ok")
	begin := make(chan struct{})
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-begin
			if err := payment.NewProcessor(repo, payment.Cascade{atlas}, nil, quiet).Process(ctx, p.ID); err != nil {
				t.Error(err)
			}
		}()
	}
	close(begin)
	wg.Wait()
	expect(ctx, t, repo, p, payment.StatusCaptured, payment.AttemptCaptured, 1)
}

// crashingRepository morre antes de gravar o resultado.
type crashingRepository struct{ *repository.Payments }

var errCrash = errors.New("processo morreu")

func (crashingRepository) SaveOutcome(context.Context, work.Lease, payment.Payment, payment.Attempt) error {
	return errCrash
}

// deadGateway não chega a enviar nada.
type deadGateway struct{ payment.Gateway }

func (deadGateway) Charge(context.Context, payment.ChargeRequest) payment.ChargeResult {
	return payment.ChargeResult{Outcome: payment.OutcomeUnknown}
}

func TestCrashAroundCharge(t *testing.T) {
	t.Run("depois de cobrar", func(t *testing.T) {
		t.Parallel()
		atlas := newAtlas(t)
		ctx, repo, p := newPayment(t, "tok_ok")
		if err := payment.NewProcessor(crashingRepository{repo}, payment.Cascade{atlas}, nil, quiet).Process(ctx, p.ID); !errors.Is(err, errCrash) {
			t.Fatal(err)
		}
		expect(ctx, t, repo, p, payment.StatusProcessing, payment.AttemptSending, 1)
		if err := processLater(ctx, repo, atlas, p.ID); err != nil {
			t.Fatal(err)
		}
		expect(ctx, t, repo, p, payment.StatusCaptured, payment.AttemptCaptured, 1)
	})
	t.Run("antes de cobrar", func(t *testing.T) {
		t.Parallel()
		atlas := newAtlas(t)
		ctx, repo, p := newPayment(t, "tok_ok")
		if err := payment.NewProcessor(crashingRepository{repo}, payment.Cascade{deadGateway{atlas}}, nil, quiet).Process(ctx, p.ID); !errors.Is(err, errCrash) {
			t.Fatal(err)
		}
		expect(ctx, t, repo, p, payment.StatusProcessing, payment.AttemptSending, 0)
		if err := processLater(ctx, repo, atlas, p.ID); err != nil {
			t.Fatal(err)
		}
		expect(ctx, t, repo, p, payment.StatusCaptured, payment.AttemptCaptured, 1)
	})
}

// frozenGateway congela entre gravar a tentativa e enviar o pedido.
type frozenGateway struct {
	payment.Gateway
	frozen, release chan struct{}
}

func (g frozenGateway) Charge(ctx context.Context, req payment.ChargeRequest) payment.ChargeResult {
	close(g.frozen)
	<-g.release
	return g.Gateway.Charge(ctx, req)
}

func TestFrozenWorkerDoesNotChargeAgain(t *testing.T) {
	t.Parallel()
	atlas := newAtlas(t)
	ctx, repo, p := newPayment(t, "tok_ok")
	g := frozenGateway{atlas, make(chan struct{}), make(chan struct{})}
	result := make(chan error, 1)
	go func() { result <- payment.NewProcessor(repo, payment.Cascade{g}, nil, quiet).Process(ctx, p.ID) }()
	select {
	case <-g.frozen:
	case err := <-result:
		t.Fatalf("terminou antes de enviar: %v", err)
	}

	// A posse vence, outro worker assume e conclui. Depois o primeiro acorda.
	if err := processLater(ctx, repo, atlas, p.ID); err != nil {
		t.Fatal(err)
	}
	close(g.release)
	if err := <-result; err != nil {
		t.Fatalf("erro = %v: não restava trabalho, a mensagem pode ser apagada", err)
	}
	expect(ctx, t, repo, p, payment.StatusCaptured, payment.AttemptCaptured, 1)
}

func TestTimeoutIsResolvedWithoutSecondCharge(t *testing.T) {
	// Cobranças no simulador logo depois do timeout.
	for card, before := range map[string]int{"tok_timeout_cobrou": 1, "tok_timeout_sem_cobranca": 0} {
		t.Run(card, func(t *testing.T) {
			t.Parallel()
			atlas := newAtlas(t)
			ctx, repo, p := newPayment(t, card)
			if err := payment.NewProcessor(repo, payment.Cascade{atlas}, nil, quiet).Process(ctx, p.ID); err != nil {
				t.Fatal(err)
			}
			expect(ctx, t, repo, p, payment.StatusUnknown, payment.AttemptUnknown, before)
			if err := processLater(ctx, repo, atlas, p.ID); err != nil {
				t.Fatal(err)
			}
			expect(ctx, t, repo, p, payment.StatusCaptured, payment.AttemptCaptured, 1)
		})
	}
}

func TestPendingChargeIsResolved(t *testing.T) {
	t.Parallel()
	atlas := newAtlas(t)
	ctx, repo, p := newPayment(t, "tok_so_webhook")
	if err := payment.NewProcessor(repo, payment.Cascade{atlas}, nil, quiet).Process(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	expect(ctx, t, repo, p, payment.StatusProcessing, payment.AttemptPending, 1)
	time.Sleep(5500 * time.Millisecond) // o simulador aprova depois de 5 s
	if err := processLater(ctx, repo, atlas, p.ID); err != nil {
		t.Fatal(err)
	}
	expect(ctx, t, repo, p, payment.StatusCaptured, payment.AttemptCaptured, 1)
}
