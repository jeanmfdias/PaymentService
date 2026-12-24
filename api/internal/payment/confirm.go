package payment

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"desafio/api/internal/work"
)

const (
	attemptPrefix     = "att_"
	doubleChargeAlert = "cobrança em dobro: o cliente pagou duas vezes, é preciso estornar uma"

	lateCaptureAlert = "cobrança de assinatura aprovada depois de recusada: conferir se o ciclo foi pago duas vezes"

	maxConfirmTries = 5
)

// Notice é o que um gateway avisou sobre uma cobrança nossa.
type Notice struct {
	Gateway   string
	AttemptID string
	Reference string
	Amount    int64
	Currency  string
}

// ConfirmCharge registra uma cobrança aprovada, venha o aviso antes ou depois da
// resposta do gateway. Pode ser repetida. Devolve false se o aviso não for da
// cobrança que vale para o pagamento: nesse caso nada muda.
//
// Tirar a posse do worker é de propósito: se ele ainda estiver no meio da
// cascata, não consegue mais abrir outra cobrança.
func (s *Service) ConfirmCharge(ctx context.Context, n Notice) (Payment, bool, error) {
	for range maxConfirmTries {
		p, a, ok, err := s.find(ctx, n)
		if err != nil || !ok {
			return Payment{}, false, err
		}
		attrs := []any{"paymentId", p.ID, "attemptId", a.ID, "gateway", n.Gateway, "providerReference", n.Reference}
		if n.Reference == "" || n.Amount != p.Amount || n.Currency != p.Currency {
			s.log.ErrorContext(ctx, "aviso de cobrança não bate com o pagamento", append(attrs, "amount", n.Amount, "currency", n.Currency)...)
			return Payment{}, false, nil
		}
		if captured, ok := p.Captured(); ok {
			if captured.ID == a.ID && captured.ProviderReference == n.Reference {
				return p, true, nil
			}
			s.log.ErrorContext(ctx, doubleChargeAlert, append(attrs, "capturedAttemptId", captured.ID)...)
			return Payment{}, false, nil
		}
		now := work.Now(s.now)
		// Gravar quando acordar a assinatura cobre o aviso que se perder abaixo: em
		// PAST_DUE, nada mais a traria de volta.
		confirmed, err := s.repo.ConfirmCapture(ctx, p, a.with(ChargeResult{Outcome: OutcomeApproved, Reference: n.Reference}), now.Add(work.DispatchGrace))
		if err != nil {
			return Payment{}, false, err
		}
		if confirmed {
			s.log.InfoContext(ctx, "cobrança confirmada pelo gateway", attrs...)
			if p.SubscriptionID != "" && p.Status == StatusDeclined {
				// O ciclo pode já ter sido cobrado de novo por causa da recusa.
				s.log.ErrorContext(ctx, lateCaptureAlert, append(attrs, "subscriptionId", p.SubscriptionID)...)
			}
			notifySubscription(ctx, s.publisher, s.log, p, now)
		}
		// Lê de novo: confirma o que foi gravado, por este aviso ou por outro.
	}
	return Payment{}, false, fmt.Errorf("pagamento da tentativa %s mudou %d vezes durante a confirmação", n.AttemptID, maxConfirmTries)
}

// notifySubscription chama a assinatura para reagir ao resultado do pagamento. Se
// o aviso se perder, o vencimento gravado nela a traz de volta.
func notifySubscription(ctx context.Context, publisher work.Publisher, log *slog.Logger, p Payment, now time.Time) {
	if p.SubscriptionID != "" {
		work.Dispatch(ctx, publisher, log, work.Due{ID: p.SubscriptionID, At: now})
	}
}

// Recheck antecipa a consulta de um pagamento em aberto. Serve para o aviso de
// recusa: quem decide o próximo passo é a cascata, no worker.
func (s *Service) Recheck(ctx context.Context, n Notice) error {
	p, _, ok, err := s.find(ctx, n)
	if err != nil || !ok || p.NextActionAt.IsZero() {
		return err
	}
	now := work.Now(s.now)
	next := now.Add(work.DispatchGrace)
	hastened, err := s.repo.Hasten(ctx, p.ID, now, next)
	if err != nil || !hastened {
		return err
	}
	work.Dispatch(ctx, s.publisher, s.log, work.Due{ID: p.ID, At: next})
	return nil
}

// find acha o pagamento e a tentativa do aviso. Um aviso de outro sistema, ou de
// um gateway que não é o da tentativa, não é erro: só não é nosso.
func (s *Service) find(ctx context.Context, n Notice) (Payment, Attempt, bool, error) {
	if id, ok := paymentIDOf(n.AttemptID); ok {
		p, err := s.Get(ctx, id)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return Payment{}, Attempt{}, false, err
		}
		for _, a := range p.Attempts {
			if a.ID == n.AttemptID && a.Gateway == n.Gateway {
				return p, a, true, nil
			}
		}
	}
	s.log.WarnContext(ctx, "aviso de uma cobrança que não conhecemos", "gateway", n.Gateway, "attemptId", n.AttemptID, "providerReference", n.Reference)
	return Payment{}, Attempt{}, false, nil
}

// paymentIDOf desfaz newAttempt.
func paymentIDOf(attemptID string) (string, bool) {
	rest, ok := strings.CutPrefix(attemptID, attemptPrefix)
	i := strings.LastIndexByte(rest, '_')
	if !ok || i <= 0 {
		return "", false
	}
	return IDPrefix + rest[:i], true
}
