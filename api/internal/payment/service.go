package payment

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"desafio/api/internal/idempotency"
)

const (
	idempotencyScope = "payment"
	idPrefix         = "pay_"

	// Maior valor que o formato do Boreal aceita: 12 dígitos e 2 decimais.
	maxAmount      = 99_999_999_999_999
	maxFieldLength = 255

	// Folga para a publicação normal acontecer antes de o pagamento ser
	// tratado como esquecido.
	dispatchGrace = 30 * time.Second
)

// Só moedas de duas casas decimais: o Boreal recebe o valor como "10.50".
var currencies = map[string]bool{"USD": true, "BRL": true, "EUR": true, "GBP": true}

// Repository é o que o domínio exige da persistência.
type Repository interface {
	// Create grava o pagamento e a chave de idempotência juntos, ou nenhum dos
	// dois. Devolve o registro que vale para a chave: o recebido, se ela era
	// nova, ou o que já existia.
	Create(ctx context.Context, p Payment, rec idempotency.Record) (idempotency.Record, error)
	// Get devolve ErrNotFound se o pagamento não existir.
	Get(ctx context.Context, id string) (Payment, error)
	// ListDue devolve candidatos vencidos até until. Pode estar atrasada.
	ListDue(ctx context.Context, until time.Time) ([]Due, error)
	// PostponeDue muda o vencimento para next só se ele ainda for d.At, e diz
	// se conseguiu.
	PostponeDue(ctx context.Context, d Due, next time.Time) (bool, error)
}

type Service struct {
	repo      Repository
	publisher Publisher
	log       *slog.Logger
	now       func() time.Time
}

func NewService(repo Repository, publisher Publisher, log *slog.Logger) *Service {
	return &Service{repo: repo, publisher: publisher, log: log, now: time.Now}
}

// CreateInput é o pedido de pagamento. As tags json entram no hash de
// idempotência: mudá-las faz repetições de pedidos antigos virarem conflito.
type CreateInput struct {
	Amount      int64  `json:"amount"`
	Currency    string `json:"currency"`
	CardToken   string `json:"cardToken"`
	CustomerRef string `json:"customerRef"`
}

func (in CreateInput) validate() error {
	switch {
	case in.Amount <= 0 || in.Amount > maxAmount:
		return fmt.Errorf("%w: amount deve estar entre 1 e %d", ErrInvalid, int64(maxAmount))
	case !currencies[in.Currency]:
		return fmt.Errorf("%w: currency não suportada", ErrInvalid)
	case strings.TrimSpace(in.CardToken) == "" || len(in.CardToken) > maxFieldLength:
		return fmt.Errorf("%w: cardToken é obrigatório e aceita até %d caracteres", ErrInvalid, maxFieldLength)
	case strings.TrimSpace(in.CustomerRef) == "" || len(in.CustomerRef) > maxFieldLength:
		return fmt.Errorf("%w: customerRef é obrigatório e aceita até %d caracteres", ErrInvalid, maxFieldLength)
	}
	return nil
}

// Create registra o pagamento. A mesma chave com o mesmo pedido devolve o
// pagamento original no estado atual; com outro pedido, ErrKeyReused.
func (s *Service) Create(ctx context.Context, key string, in CreateInput) (Payment, error) {
	if err := in.validate(); err != nil {
		return Payment{}, err
	}
	now := s.now().UTC().Truncate(time.Millisecond)
	p := Payment{
		ID:           idPrefix + rand.Text(),
		Status:       StatusProcessing,
		Amount:       in.Amount,
		Currency:     in.Currency,
		CardToken:    in.CardToken,
		CustomerRef:  in.CustomerRef,
		CreatedAt:    now,
		NextActionAt: now.Add(dispatchGrace),
	}
	rec, err := idempotency.NewRecord(idempotencyScope, key, p.ID, in, now)
	if err != nil {
		return Payment{}, err
	}
	current, err := s.repo.Create(ctx, p, rec)
	if err != nil {
		return Payment{}, err
	}
	if current.RequestHash != rec.RequestHash {
		return Payment{}, idempotency.ErrKeyReused
	}
	if current.ResourceID != p.ID {
		return s.repo.Get(ctx, current.ResourceID)
	}
	s.dispatch(ctx, p)
	return p, nil
}

func (s *Service) Get(ctx context.Context, id string) (Payment, error) {
	// Um id que nunca geramos nem chega ao banco, que recusa chaves longas.
	if !strings.HasPrefix(id, idPrefix) || len(id) > maxFieldLength {
		return Payment{}, ErrNotFound
	}
	return s.repo.Get(ctx, id)
}
