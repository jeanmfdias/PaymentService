package subscription

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"desafio/api/internal/payment"
	"desafio/api/internal/work"
)

const (
	maxConflicts = 10

	// As datas são gravadas com 4 dígitos no ano. A folga é para os vencimentos
	// que contam a partir de now.
	maxYear = 9000
)

// ProcessRepository é o que a renovação exige da persistência. As escritas só
// valem se a assinatura não mudou desde a leitura. Se mudou, devolvem ErrConflict.
type ProcessRepository interface {
	Get(ctx context.Context, id string) (Subscription, error)
	Update(ctx context.Context, s Subscription) error
	// OpenCharge grava juntos a assinatura, a cobrança e o pagamento, só se os
	// pagamentos em declined continuarem recusados.
	OpenCharge(ctx context.Context, s Subscription, c Charge, p payment.Payment, declined []string) error
	// ListDue devolve todas as que acordam até until. Pode estar atrasada.
	ListDue(ctx context.Context, until time.Time) ([]string, error)
}

type Payments interface {
	Get(ctx context.Context, id string) (payment.Payment, error)
}

// Processor renova as assinaturas. Não há posse: vários podem rodar juntos na
// mesma, porque cada passo é uma escrita que só um deles consegue fazer.
type Processor struct {
	repo      ProcessRepository
	payments  Payments
	publisher work.Publisher
	log       *slog.Logger
	now       func() time.Time
}

func NewProcessor(repo ProcessRepository, payments Payments, publisher work.Publisher, log *slog.Logger) *Processor {
	return &Processor{repo: repo, payments: payments, publisher: publisher, log: log, now: time.Now}
}

// Process avança uma assinatura até não haver mais o que fazer agora.
func (p *Processor) Process(ctx context.Context, id string) error {
	return p.advance(ctx, id, time.Time{})
}

// RunRenewals processa o que venceu até until, que pode ser no futuro, e diz
// quantas assinaturas encontrou. Só abre as cobranças: o resultado vem do worker,
// e o que ainda estiver vencido em until segue depois dele, sem nova chamada.
func (p *Processor) RunRenewals(ctx context.Context, until time.Time) (int, error) {
	switch {
	case until.IsZero():
		return 0, fmt.Errorf("%w: now é obrigatório, no formato 2027-01-15T12:00:00Z", ErrInvalid)
	case until.Year() > maxYear:
		return 0, fmt.Errorf("%w: now aceita até o ano %d", ErrInvalid, maxYear)
	}
	until = until.UTC().Truncate(time.Millisecond)
	ids, err := p.repo.ListDue(ctx, until)
	if err != nil {
		return 0, err
	}
	var failures []error
	for _, id := range ids {
		if err := p.advance(ctx, id, until); err != nil {
			// Uma assinatura com problema não impede as outras.
			failures = append(failures, fmt.Errorf("renovar %s: %w", id, err))
		}
	}
	p.log.InfoContext(ctx, "renovações processadas", "until", until, "count", len(ids), "failures", len(failures))
	return len(ids), errors.Join(failures...)
}

func (p *Processor) advance(ctx context.Context, id string, until time.Time) error {
	conflicts := 0
	for {
		s, err := p.repo.Get(ctx, id)
		if err != nil {
			return err
		}
		done, err := p.step(ctx, s, until)
		if errors.Is(err, ErrConflict) && conflicts < maxConflicts {
			conflicts++
			continue
		}
		if err != nil || done {
			return err
		}
	}
}

// step faz uma transição e diz se não resta outra a fazer agora.
func (p *Processor) step(ctx context.Context, s Subscription, until time.Time) (bool, error) {
	clock := work.Now(p.now)
	extended := until.After(s.RunUntil)
	if extended {
		s.RunUntil = until
	}
	now := clock
	if s.RunUntil.After(now) {
		now = s.RunUntil
	}

	charges := s.cycleCharges()
	var (
		last payment.Payment
		paid bool
		ids  []string
	)
	for _, c := range charges {
		var err error
		if last, err = p.payments.Get(ctx, c.PaymentID); err != nil {
			return false, fmt.Errorf("ler pagamento %s da assinatura: %w", c.PaymentID, err)
		}
		// Olha todas: um webhook atrasado pode aprovar uma que constava recusada, e
		// tentar de novo cobraria o ciclo duas vezes.
		_, captured := last.Captured()
		paid = paid || captured
		ids = append(ids, c.PaymentID)
	}

	switch {
	case s.Charging && !concluded(last):
		// O aviso de conclusão, ou WakeAt, traz a assinatura de volta.
		if extended {
			return true, p.repo.Update(ctx, s)
		}
		return true, nil
	case paid:
		s.renew(now, clock)
	case s.Charging:
		s.decline(charges[len(charges)-1], last, now, clock)
	case s.due(now):
		c, opened := s.open(now, clock)
		if err := p.repo.OpenCharge(ctx, s, c, opened, ids); err != nil {
			return false, err
		}
		p.log.InfoContext(ctx, "cobrança de assinatura aberta", "subscriptionId", s.ID, "paymentId", c.PaymentID, "cycle", c.Cycle, "try", c.Try, "dueAt", c.DueAt)
		work.Dispatch(ctx, p.publisher, p.log, work.Due{ID: opened.ID, At: opened.NextActionAt})
		return true, nil
	case !s.WakeAt.Equal(s.NextChargeAt):
		// Acordada à toa, pela aprovação atrasada de um ciclo já fechado.
		s.WakeAt = s.NextChargeAt
		return true, p.repo.Update(ctx, s)
	default:
		return true, nil
	}
	if err := p.repo.Update(ctx, s); err != nil {
		return false, err
	}
	p.log.InfoContext(ctx, "assinatura atualizada", "subscriptionId", s.ID, "status", s.Status, "paymentId", last.ID, "cycle", s.Cycle, "nextChargeAt", s.NextChargeAt)
	return false, nil
}

// concluded diz se já se sabe o resultado do pagamento.
func concluded(p payment.Payment) bool {
	_, captured := p.Captured()
	return captured || p.Status == payment.StatusDeclined
}
