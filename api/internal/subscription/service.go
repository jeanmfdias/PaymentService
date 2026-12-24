package subscription

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"desafio/api/internal/idempotency"
	"desafio/api/internal/payment"
	"desafio/api/internal/work"
)

const (
	idempotencyScope = "subscription"
	maxIntervalDays  = 3650
	maxIDLength      = 255
)

// Repository é o que a criação e a consulta exigem da persistência.
type Repository interface {
	// Create grava a assinatura e a chave de idempotência juntas, ou nenhuma das
	// duas. Devolve o registro que vale para a chave.
	Create(ctx context.Context, s Subscription, rec idempotency.Record) (idempotency.Record, error)
	// Get devolve ErrNotFound se a assinatura não existir. As cobranças vêm em ordem.
	Get(ctx context.Context, id string) (Subscription, error)
}

type Service struct {
	repo      Repository
	publisher work.Publisher
	log       *slog.Logger
	now       func() time.Time
}

func NewService(repo Repository, publisher work.Publisher, log *slog.Logger) *Service {
	return &Service{repo: repo, publisher: publisher, log: log, now: time.Now}
}

// CreateInput é o pedido de assinatura. As tags json entram no hash de
// idempotência, como em payment.CreateInput.
type CreateInput struct {
	payment.CreateInput
	IntervalDays int `json:"intervalDays"`
}

// Create registra a assinatura com a primeira cobrança já vencida. Quem a abre é o
// worker, como todas as outras.
func (s *Service) Create(ctx context.Context, key string, in CreateInput) (Subscription, error) {
	if err := in.Validate(); err != nil {
		return Subscription{}, err
	}
	if in.IntervalDays < 1 || in.IntervalDays > maxIntervalDays {
		return Subscription{}, fmt.Errorf("%w: intervalDays deve estar entre 1 e %d", ErrInvalid, maxIntervalDays)
	}
	now := work.Now(s.now)
	sub := Subscription{
		ID: IDPrefix + rand.Text(), Status: StatusActive, Amount: in.Amount, Currency: in.Currency,
		CardToken: in.CardToken, CustomerRef: in.CustomerRef, IntervalDays: in.IntervalDays,
		NextChargeAt: now, Cycle: 1, CycleDueAt: now, CreatedAt: now,
		WakeAt: now.Add(work.DispatchGrace), Version: 1,
	}
	rec, err := idempotency.NewRecord(idempotencyScope, key, sub.ID, in, now)
	if err != nil {
		return Subscription{}, err
	}
	current, err := s.repo.Create(ctx, sub, rec)
	if err != nil {
		return Subscription{}, err
	}
	if current.RequestHash != rec.RequestHash {
		return Subscription{}, idempotency.ErrKeyReused
	}
	if current.ResourceID != sub.ID {
		return s.repo.Get(ctx, current.ResourceID)
	}
	s.log.InfoContext(ctx, "assinatura criada", "subscriptionId", sub.ID, "amount", sub.Amount, "currency", sub.Currency, "intervalDays", sub.IntervalDays)
	work.Dispatch(ctx, s.publisher, s.log, work.Due{ID: sub.ID, At: sub.WakeAt})
	return sub, nil
}

func (s *Service) Get(ctx context.Context, id string) (Subscription, error) {
	if !strings.HasPrefix(id, IDPrefix) || len(id) > maxIDLength {
		return Subscription{}, ErrNotFound
	}
	return s.repo.Get(ctx, id)
}
