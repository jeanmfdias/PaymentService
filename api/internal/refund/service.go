package refund

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"desafio/api/internal/idempotency"
	"desafio/api/internal/payment"
	"desafio/api/internal/work"
)

const idempotencyScope = "refund"

// Repository é o que o pedido e a consulta exigem da persistência.
type Repository interface {
	// Create grava, juntos ou nada, o estorno, a chave de idempotência e a reserva
	// do valor no saldo. Se a chave já existir, devolve o registro dela, mesmo que
	// não haja mais saldo. Devolve ErrInsufficientBalance se as reservas e os estornos passarem de captured.
	Create(ctx context.Context, r Refund, rec idempotency.Record, captured int64) (idempotency.Record, error)
	// Get devolve ErrNotFound se o estorno não existir.
	Get(ctx context.Context, id string) (Refund, error)
}

type Payments interface {
	Get(ctx context.Context, id string) (payment.Payment, error)
}

type Service struct {
	repo      Repository
	payments  Payments
	publisher work.Publisher
	log       *slog.Logger
	now       func() time.Time
}

func NewService(repo Repository, payments Payments, publisher work.Publisher, log *slog.Logger) *Service {
	return &Service{repo: repo, payments: payments, publisher: publisher, log: log, now: time.Now}
}

type CreateInput struct {
	Amount int64 `json:"amount"`
}

// request é o que entra no hash de idempotência. Com o pagamento nele, a mesma
// chave usada em outro pagamento é conflito, e não um segundo estorno.
type request struct {
	PaymentID string `json:"paymentId"`
	Amount    int64  `json:"amount"`
}

// Create registra o estorno e reserva o saldo. Quem estorna é o worker.
func (s *Service) Create(ctx context.Context, paymentID, key string, in CreateInput) (Refund, error) {
	if in.Amount <= 0 {
		return Refund{}, fmt.Errorf("%w: amount deve ser maior que zero", ErrInvalid)
	}
	now := work.Now(s.now)
	r := Refund{ID: newID(paymentID), PaymentID: paymentID, Amount: in.Amount, Status: StatusProcessing,
		CreatedAt: now, NextActionAt: now.Add(work.DispatchGrace)}
	rec, err := idempotency.NewRecord(idempotencyScope, key, r.ID, request{paymentID, in.Amount}, now)
	if err != nil {
		return Refund{}, err
	}
	p, err := s.payments.Get(ctx, paymentID)
	if err != nil {
		return Refund{}, err
	}
	charge, ok := p.Captured()
	if !ok {
		return Refund{}, ErrNotRefundable
	}
	r.Gateway, r.ChargeReference = charge.Gateway, charge.ProviderReference
	current, err := s.repo.Create(ctx, r, rec, p.Amount)
	if err != nil {
		return Refund{}, err
	}
	if current.RequestHash != rec.RequestHash {
		return Refund{}, idempotency.ErrKeyReused
	}
	if current.ResourceID != r.ID {
		return s.repo.Get(ctx, current.ResourceID)
	}
	s.log.InfoContext(ctx, "estorno aceito", "paymentId", paymentID, "refundId", r.ID, "amount", r.Amount)
	work.Dispatch(ctx, s.publisher, s.log, work.Due{ID: r.ID, At: r.NextActionAt})
	return r, nil
}

func (s *Service) Get(ctx context.Context, id string) (Refund, error) {
	if _, ok := PaymentIDOf(id); !ok {
		return Refund{}, ErrNotFound
	}
	return s.repo.Get(ctx, id)
}
