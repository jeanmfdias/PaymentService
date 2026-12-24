package refund

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"desafio/api/internal/work"
)

// stuckAfter é quando um estorno sem confirmação passa a exigir uma pessoa. O
// gateway desiste do webhook em menos de um minuto.
const stuckAfter = 5 * time.Minute

// ProcessRepository é o que o processamento exige da persistência. As escritas
// devolvem work.ErrLeaseLost se a posse não for mais de lease.
type ProcessRepository interface {
	Claim(ctx context.Context, lease work.Lease, now time.Time) (bool, error)
	Get(ctx context.Context, id string) (Refund, error)
	// MarkSent grava SentAt e KnownNotices antes da chamada ao gateway.
	MarkSent(ctx context.Context, lease work.Lease, r Refund) error
	// Postpone grava SentAt e o próximo vencimento, e encerra a posse.
	Postpone(ctx context.Context, lease work.Lease, r Refund) error
	// Fail conclui o estorno como FAILED e devolve a reserva ao saldo.
	Fail(ctx context.Context, lease work.Lease, r Refund) error
}

// Processor estorna o que chega pela fila.
type Processor struct {
	repo     ProcessRepository
	ledger   *Ledger
	gateways []Gateway
	log      *slog.Logger
	now      func() time.Time
}

func NewProcessor(repo ProcessRepository, ledger *Ledger, gateways []Gateway, log *slog.Logger) *Processor {
	return &Processor{repo: repo, ledger: ledger, gateways: gateways, log: log, now: time.Now}
}

// Process avança um estorno. Pode ser chamado várias vezes, e ao mesmo tempo,
// para o mesmo id.
func (s *Processor) Process(ctx context.Context, id string) error {
	now := work.Now(s.now)
	lease := work.NewLease(id, now)
	claimed, err := s.repo.Claim(ctx, lease, now)
	if err != nil {
		return err
	}
	if !claimed {
		s.log.InfoContext(ctx, "mensagem ignorada: estorno concluído ou com outro worker", "refundId", id)
		return nil
	}
	r, err := s.repo.Get(ctx, id)
	if err != nil {
		return err
	}
	err = s.advance(ctx, lease, r)
	if errors.Is(err, work.ErrLeaseLost) {
		// Outro worker assumiu e já concluiu: não resta trabalho.
		if current, getErr := s.repo.Get(ctx, id); getErr == nil && current.Status != StatusProcessing {
			return nil
		}
	}
	return err
}

func (s *Processor) advance(ctx context.Context, lease work.Lease, r Refund) error {
	i := slices.IndexFunc(s.gateways, func(g Gateway) bool { return g.Name() == r.Gateway })
	if i < 0 {
		return fmt.Errorf("gateway %q do estorno %s não está configurado", r.Gateway, r.ID)
	}
	g, previous := s.gateways[i], r.SentAt
	if !previous.IsZero() && !g.Idempotent() {
		// Reenviar poderia estornar de novo, e o gateway não tem consulta de
		// estornos. Resta o aviso que ele manda por webhook.
		found, err := s.ledger.FindLostResponse(ctx, r, work.Now(s.now))
		if err != nil || found {
			return err
		}
		return s.wait(ctx, lease, r)
	}

	if !g.Idempotent() {
		known, err := s.ledger.unclaimedReferences(ctx, r.PaymentID)
		if err != nil {
			return err
		}
		r.KnownNotices = known
	}
	r.SentAt = work.Now(s.now)
	if err := s.repo.MarkSent(ctx, lease, r); err != nil {
		return err
	}
	// Mesmo que este worker congele aqui e perca a posse, enviar é seguro: o
	// próximo só reenvia se o gateway for idempotente.
	result := g.Refund(ctx, Request{RefundID: r.ID, ChargeReference: r.ChargeReference, Amount: r.Amount})
	s.logResult(ctx, r, result)

	switch result.Outcome {
	case OutcomeSucceeded:
		return s.ledger.RecordResponse(ctx, r, Confirmation{Reference: result.Reference, Amount: r.Amount, At: work.Now(s.now)})
	case OutcomeRefused:
		if previous.IsZero() || r.SentAt.Sub(previous) >= work.SettleTime {
			return s.repo.Fail(ctx, lease, r)
		}
		// A recusa vale só para este envio: o anterior ainda pode ter efeito.
	case OutcomeNotProcessed:
		r.SentAt = previous
	}
	return s.wait(ctx, lease, r)
}

func (s *Processor) wait(ctx context.Context, lease work.Lease, r Refund) error {
	now := work.Now(s.now)
	if now.Sub(r.CreatedAt) >= stuckAfter {
		s.log.ErrorContext(ctx, "estorno sem confirmação: confira no painel do gateway",
			"paymentId", r.PaymentID, "refundId", r.ID, "gateway", r.Gateway, "chargeReference", r.ChargeReference, "amount", r.Amount)
	}
	r.NextActionAt = work.RecheckAt(r.CreatedAt, now)
	return s.repo.Postpone(ctx, lease, r)
}

func (s *Processor) logResult(ctx context.Context, r Refund, result Result) {
	attrs := []any{"paymentId", r.PaymentID, "refundId", r.ID, "gateway", r.Gateway, "outcome", result.Outcome, "providerReference", result.Reference}
	if result.Err != nil {
		s.log.WarnContext(ctx, "estorno enviado", append(attrs, "error", result.Err)...)
		return
	}
	s.log.InfoContext(ctx, "estorno enviado", attrs...)
}
