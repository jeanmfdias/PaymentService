package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"desafio/api/internal/payment"
	"desafio/api/internal/refund"
	"desafio/api/internal/work"
)

var (
	ErrUnknownGateway   = errors.New("gateway desconhecido")
	ErrInvalidSignature = errors.New("assinatura inválida")
	ErrInvalidEvent     = errors.New("evento ilegível")
)

const (
	chargeSucceeded = "charge.succeeded"
	chargeFailed    = "charge.failed"
	refundSucceeded = "refund.succeeded"
)

// Event tem o mesmo formato nos dois gateways, com valores em centavos.
type Event struct {
	ID           string `json:"id"`
	Type         string `json:"type"`
	ChargeID     string `json:"charge_id"`
	AttemptID    string `json:"attempt_id"`
	Amount       int64  `json:"amount"`
	Currency     string `json:"currency"`
	RefundID     string `json:"refund_id"`
	RefundAmount int64  `json:"refund_amount"`
}

type Payments interface {
	ConfirmCharge(ctx context.Context, n payment.Notice) (payment.Payment, bool, error)
	Recheck(ctx context.Context, n payment.Notice) error
}

type Refunds interface {
	RecordNotice(ctx context.Context, paymentID string, c refund.Confirmation) error
}

type Service struct {
	verifiers map[string]Verifier
	payments  Payments
	refunds   Refunds
	log       *slog.Logger
	now       func() time.Time
}

// NewService recebe um Verifier por gateway. Só esses têm webhook.
func NewService(verifiers map[string]Verifier, payments Payments, refunds Refunds, log *slog.Logger) *Service {
	return &Service{verifiers: verifiers, payments: payments, refunds: refunds, log: log, now: time.Now}
}

// Receive confere a assinatura e aplica o evento. Sem erro, o efeito já está
// gravado, e o gateway pode parar de insistir.
//
// Não guarda os ids dos eventos, porque cada efeito já é único por si: um
// pagamento só é capturado uma vez, e cada estorno conta uma vez pelo id dele.
// Isso vale também quando a resposta HTTP e o aviso trazem a mesma notícia.
func (s *Service) Receive(ctx context.Context, gateway string, h http.Header, body []byte) error {
	verify, ok := s.verifiers[gateway]
	if !ok {
		return ErrUnknownGateway
	}
	if !verify(h, body, s.now()) {
		s.log.WarnContext(ctx, "webhook recusado: assinatura inválida", "gateway", gateway)
		return ErrInvalidSignature
	}
	var e Event
	if err := json.Unmarshal(body, &e); err != nil || e.ID == "" || e.Type == "" {
		return ErrInvalidEvent
	}
	s.log.InfoContext(ctx, "webhook recebido", "gateway", gateway, "eventId", e.ID, "type", e.Type,
		"attemptId", e.AttemptID, "providerReference", e.ChargeID)
	if err := s.apply(ctx, gateway, e); err != nil {
		return fmt.Errorf("aplicar evento %s do %s: %w", e.ID, gateway, err)
	}
	return nil
}

func (s *Service) apply(ctx context.Context, gateway string, e Event) error {
	notice := payment.Notice{Gateway: gateway, AttemptID: e.AttemptID, Reference: e.ChargeID, Amount: e.Amount, Currency: e.Currency}
	switch e.Type {
	case chargeSucceeded:
		_, _, err := s.payments.ConfirmCharge(ctx, notice)
		return err
	case chargeFailed:
		return s.payments.Recheck(ctx, notice)
	case refundSucceeded:
		if e.RefundID == "" || e.RefundAmount <= 0 {
			return ErrInvalidEvent
		}
		// Só se estorna o que foi cobrado, então o aviso também confirma a cobrança.
		// Se ela não for a que vale para o pagamento, o saldo dele não muda.
		p, ok, err := s.payments.ConfirmCharge(ctx, notice)
		if err != nil || !ok {
			return err
		}
		return s.refunds.RecordNotice(ctx, p.ID, refund.Confirmation{Reference: e.RefundID, Amount: e.RefundAmount, At: work.Now(s.now)})
	}
	s.log.InfoContext(ctx, "tipo de evento ignorado", "gateway", gateway, "eventId", e.ID, "type", e.Type)
	return nil
}
