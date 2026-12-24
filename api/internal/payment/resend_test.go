package payment_test

import (
	"context"
	"testing"
	"time"

	"desafio/api/internal/payment"
	"desafio/api/internal/repository"
)

// scriptedGateway responde o que cada passo do teste definir. O simulador não
// gera uma cobrança que conclui depois de o reenvio ser recusado.
type scriptedGateway struct {
	charge, lookup payment.Outcome
	reference      string // devolvida por Charge
	charges        int
	name           string
	repeats        bool // sem idempotência, como o Boreal
	code           string
	accepted       bool
}

func (g *scriptedGateway) Name() string {
	if g.name == "" {
		return "atlas"
	}
	return g.name
}

func (g *scriptedGateway) Idempotent() bool { return !g.repeats }

func (g *scriptedGateway) Charge(context.Context, payment.ChargeRequest) payment.ChargeResult {
	g.charges++
	return payment.ChargeResult{Outcome: g.charge, DeclineCode: g.code, Reference: g.reference, Accepted: g.accepted}
}

func (g *scriptedGateway) Lookup(context.Context, string) payment.ChargeResult {
	return payment.ChargeResult{Outcome: g.lookup}
}

func processAt(ctx context.Context, t *testing.T, repo *repository.Payments, g payment.Gateway, id string, at time.Time) payment.Payment {
	t.Helper()
	proc := payment.NewProcessor(repo, payment.Cascade{g}, nil, quiet)
	proc.SetClock(func() time.Time { return at })
	if err := proc.Process(ctx, id); err != nil {
		t.Fatal(err)
	}
	p, err := repo.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func expectUnknown(t *testing.T, p payment.Payment) {
	t.Helper()
	if p.Status != payment.StatusUnknown || p.NextActionAt.IsZero() {
		t.Fatalf("status = %s com próximo vencimento %v, esperava UNKNOWN com nova consulta", p.Status, p.NextActionAt)
	}
}

// O "não processado" do reenvio não diz nada sobre o pedido original, que ainda
// pode estar em andamento no gateway.
func TestRefusedResendKeepsPaymentUnknown(t *testing.T) {
	t.Parallel()
	ctx, repo, p := newPayment(t, "tok_ok")
	g := &scriptedGateway{charge: payment.OutcomeUnknown}
	start := time.Now()
	expectUnknown(t, processAt(ctx, t, repo, g, p.ID, start))

	g.lookup, g.charge = payment.OutcomeNotFound, payment.OutcomeNotProcessed
	expectUnknown(t, processAt(ctx, t, repo, g, p.ID, start.Add(10*time.Second)))

	g.lookup = payment.OutcomeApproved // o pedido original concluiu
	if got := processAt(ctx, t, repo, g, p.ID, start.Add(30*time.Second)); got.Status != payment.StatusCaptured {
		t.Fatalf("status = %s, esperava CAPTURED", got.Status)
	}
}

// Um reenvio sem resposta também pode ter cobrado: o prazo conta a partir dele,
// e não do primeiro envio.
func TestPaymentIsDeclinedOnlyAfterLastSendSettles(t *testing.T) {
	t.Parallel()
	ctx, repo, p := newPayment(t, "tok_ok")
	g := &scriptedGateway{charge: payment.OutcomeUnknown, lookup: payment.OutcomeNotFound}
	start := time.Now()
	expectUnknown(t, processAt(ctx, t, repo, g, p.ID, start))
	expectUnknown(t, processAt(ctx, t, repo, g, p.ID, start.Add(time.Hour)))

	g.charge = payment.OutcomeNotProcessed
	expectUnknown(t, processAt(ctx, t, repo, g, p.ID, start.Add(time.Hour+30*time.Second)))

	got := processAt(ctx, t, repo, g, p.ID, start.Add(2*time.Hour))
	if got.Status != payment.StatusDeclined || got.Attempts[0].Status != payment.AttemptFailed || !got.NextActionAt.IsZero() {
		t.Fatalf("pagamento = %+v, esperava DECLINED definitivo", got)
	}
	if g.charges != 4 {
		t.Fatalf("%d envios, esperava 4", g.charges)
	}
}

// Com a referência do gateway a cobrança existe, mesmo que uma consulta venha
// vazia: nenhum prazo permite concluir que ela não foi processada.
func TestAcceptedChargeIsNeverTreatedAsNotProcessed(t *testing.T) {
	t.Parallel()
	ctx, repo, p := newPayment(t, "tok_ok")
	g := &scriptedGateway{charge: payment.OutcomePending, reference: "at_1"}
	start := time.Now()
	if got := processAt(ctx, t, repo, g, p.ID, start); got.Status != payment.StatusProcessing {
		t.Fatalf("status = %s, esperava PROCESSING", got.Status)
	}

	g.lookup, g.charge, g.reference = payment.OutcomeNotFound, payment.OutcomeNotProcessed, ""
	for _, after := range []time.Duration{time.Hour, 2 * time.Hour} {
		got := processAt(ctx, t, repo, g, p.ID, start.Add(after))
		expectUnknown(t, got)
		if ref := got.Attempts[0].ProviderReference; ref != "at_1" {
			t.Fatalf("referência = %q, esperava at_1", ref)
		}
	}

	g.lookup = payment.OutcomeApproved
	if got := processAt(ctx, t, repo, g, p.ID, start.Add(3*time.Hour)); got.Status != payment.StatusCaptured {
		t.Fatalf("status = %s, esperava CAPTURED", got.Status)
	}
}
