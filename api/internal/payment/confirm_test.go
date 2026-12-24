package payment_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"desafio/api/internal/payment"
	"desafio/api/internal/work"
)

// hookGateway responde result depois de rodar during, como se um webhook chegasse
// no meio da cobrança.
type hookGateway struct {
	payment.Gateway
	name    string
	during  func(req payment.ChargeRequest)
	result  payment.ChargeResult
	charges int
}

func (g *hookGateway) Name() string { return g.name }
func (g *hookGateway) Charge(_ context.Context, req payment.ChargeRequest) payment.ChargeResult {
	g.charges++
	if g.during != nil {
		g.during(req)
	}
	return g.result
}

func confirm(ctx context.Context, t *testing.T, svc *payment.Service, n payment.Notice, want bool) {
	t.Helper()
	if _, ok, err := svc.ConfirmCharge(ctx, n); err != nil || ok != want {
		t.Errorf("confirmação = %v, %v, esperava %v", ok, err, want)
	}
}

func noticeOf(p payment.Payment, attemptID string) payment.Notice {
	return payment.Notice{Gateway: "a", AttemptID: attemptID, Reference: "at_1", Amount: p.Amount, Currency: p.Currency}
}

// O webhook de aprovação chega antes da resposta. Qualquer que seja a resposta
// depois dele, o pagamento fica capturado e não vai para o outro gateway.
func TestWebhookBeforeResponse(t *testing.T) {
	for name, result := range map[string]payment.ChargeResult{
		"aprovado":       {Outcome: payment.OutcomeApproved, Reference: "at_1"},
		"sem resposta":   {Outcome: payment.OutcomeUnknown},
		"não processado": {Outcome: payment.OutcomeNotProcessed},
		"do not honor":   {Outcome: payment.OutcomeDeclined, DeclineCode: payment.DeclineDoNotHonor},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, repo, p := newPayment(t, "tok_ok")
			svc := payment.NewService(repo, &recorder{}, quiet)
			second := &hookGateway{name: "b", result: payment.ChargeResult{Outcome: payment.OutcomeApproved, Reference: "bo_1"}}
			first := &hookGateway{name: "a", result: result, during: func(req payment.ChargeRequest) {
				confirm(ctx, t, svc, noticeOf(p, req.AttemptID), true)
				confirm(ctx, t, svc, noticeOf(p, req.AttemptID), true) // entrega repetida
			}}
			for _, offset := range []time.Duration{0, time.Hour} {
				if err := run(ctx, repo, payment.Cascade{first, second}, p.ID, offset); err != nil {
					t.Fatal(err)
				}
			}
			got, err := repo.Get(ctx, p.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != payment.StatusCaptured || len(got.Attempts) != 1 || got.Attempts[0].ProviderReference != "at_1" || !got.NextActionAt.IsZero() {
				t.Fatalf("pagamento = %+v", got)
			}
			if first.charges != 1 || second.charges != 0 {
				t.Fatalf("cobranças = %d e %d, esperava 1 e 0", first.charges, second.charges)
			}
		})
	}
}

// Um aviso que não é da cobrança do pagamento não muda nada.
func TestForeignNoticeIsIgnored(t *testing.T) {
	t.Parallel()
	ctx, repo, p := newPayment(t, "tok_ok")
	svc := payment.NewService(repo, &recorder{}, quiet)
	g := &hookGateway{name: "a", result: payment.ChargeResult{Outcome: payment.OutcomeUnknown}}
	if err := run(ctx, repo, payment.Cascade{g}, p.ID, 0); err != nil {
		t.Fatal(err)
	}
	before, err := repo.Get(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	valid := noticeOf(p, before.Attempts[0].ID)
	for name, change := range map[string]func(*payment.Notice){
		"outro gateway":      func(n *payment.Notice) { n.Gateway = "b" },
		"outra tentativa":    func(n *payment.Notice) { n.AttemptID += "9" },
		"outro pagamento":    func(n *payment.Notice) { n.AttemptID = "att_X_1" },
		"id de outro padrão": func(n *payment.Notice) { n.AttemptID = "pedido-1" },
		"sem id":             func(n *payment.Notice) { n.AttemptID = "" },
		"outro valor":        func(n *payment.Notice) { n.Amount++ },
		"outra moeda":        func(n *payment.Notice) { n.Currency = "BRL" },
		"sem referência":     func(n *payment.Notice) { n.Reference = "" },
	} {
		n := valid
		change(&n)
		confirm(ctx, t, svc, n, false)
		if got, err := repo.Get(ctx, p.ID); err != nil || got.Status != payment.StatusUnknown {
			t.Fatalf("%s mudou o pagamento para %s (%v)", name, got.Status, err)
		}
	}
	confirm(ctx, t, svc, valid, true)
	// Já capturado: outra cobrança da mesma tentativa seria uma cobrança em dobro.
	valid.Reference = "at_2"
	var logs bytes.Buffer
	confirm(ctx, t, payment.NewService(repo, &recorder{}, slog.New(slog.NewJSONHandler(&logs, nil))), valid, false)
	if !strings.Contains(logs.String(), `"level":"ERROR","msg":"cobrança em dobro`) {
		t.Errorf("sem alerta de cobrança em dobro: %s", logs.String())
	}
}

// O aviso de recusa só antecipa a consulta: quem decide é a cascata.
func TestFailureNoticeHastensPayment(t *testing.T) {
	t.Parallel()
	ctx, repo, p := newPayment(t, "tok_ok")
	queue := &recorder{}
	svc := payment.NewService(repo, queue, quiet)
	g := &hookGateway{name: "a", result: payment.ChargeResult{Outcome: payment.OutcomePending, Reference: "at_1"}}
	g.during = func(req payment.ChargeRequest) {
		if err := svc.Recheck(ctx, noticeOf(p, req.AttemptID)); err != nil {
			t.Error(err)
		}
		if queue.count[p.ID] != 0 {
			t.Error("republicou um pagamento que está com um worker")
		}
	}
	if err := run(ctx, repo, payment.Cascade{g}, p.ID, 0); err != nil {
		t.Fatal(err)
	}
	current, err := repo.Get(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	notice := noticeOf(p, current.Attempts[0].ID)
	if err := svc.Recheck(ctx, notice); err != nil {
		t.Fatal(err)
	}
	if queue.count[p.ID] != 1 {
		t.Fatalf("%d publicações, esperava 1", queue.count[p.ID])
	}
	confirm(ctx, t, svc, notice, true)
	if err := svc.Recheck(ctx, notice); err != nil {
		t.Fatal(err)
	}
	if queue.count[p.ID] != 1 {
		t.Fatal("republicou um pagamento concluído")
	}
	if ok, err := repo.Claim(ctx, work.NewLease(p.ID, time.Now().Add(time.Hour)), time.Now().Add(time.Hour)); err != nil || ok {
		t.Fatalf("pagamento concluído ainda aceita posse: %v, %v", ok, err)
	}
}
