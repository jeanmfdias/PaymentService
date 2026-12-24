package payment

import (
	"context"
	"fmt"
	"time"
)

const (
	// Prazo para o pagamento republicado avançar antes de vencer de novo. Fica
	// acima do visibility timeout da fila (60 s), para não duplicar mensagens
	// que ainda estão em processamento.
	redispatchDelay = 2 * time.Minute

	publishTimeout = 3 * time.Second
)

// Due é um pagamento pendente e o momento em que ele vence.
type Due struct {
	PaymentID string
	At        time.Time
}

// Publisher avisa o worker de que há um pagamento a processar.
type Publisher interface {
	Publish(ctx context.Context, due Due) error
}

// RedispatchDue devolve à fila os pagamentos vencidos até now e diz quantos
// publicou. Várias réplicas podem rodar juntas.
//
// O vencimento é adiado antes de publicar. Só uma réplica consegue adiá-lo, e
// se ela morrer antes de publicar o pagamento apenas vence de novo.
func (s *Service) RedispatchDue(ctx context.Context, now time.Time) (int, error) {
	due, err := s.repo.ListDue(ctx, now)
	if err != nil {
		return 0, err
	}
	next := now.UTC().Truncate(time.Millisecond).Add(redispatchDelay)
	published := 0
	for _, d := range due {
		if ctx.Err() != nil {
			return published, nil // encerrando: o resto continua vencido
		}
		ok, err := s.redispatch(ctx, d, next)
		if err != nil {
			// Banco ou fila fora: insistir só adiaria os outros à toa.
			return published, err
		}
		if ok {
			published++
		}
	}
	return published, nil
}

func (s *Service) redispatch(ctx context.Context, d Due, next time.Time) (bool, error) {
	// Um encerramento não deve cortar entre adiar e publicar.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*publishTimeout)
	defer cancel()
	claimed, err := s.repo.PostponeDue(ctx, d, next)
	if err != nil {
		return false, err
	}
	if !claimed {
		return false, nil
	}
	if err := s.publisher.Publish(ctx, Due{PaymentID: d.PaymentID, At: next}); err != nil {
		return false, fmt.Errorf("republicar: %w", err)
	}
	return true, nil
}

// dispatch publica um pagamento recém-criado. A falha não é erro para o
// cliente: o pagamento está gravado e RedispatchDue o publica depois.
func (s *Service) dispatch(ctx context.Context, p Payment) {
	// Se o cliente desconectar, a publicação ainda vale a pena.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), publishTimeout)
	defer cancel()
	if err := s.publisher.Publish(ctx, Due{PaymentID: p.ID, At: p.NextActionAt}); err != nil {
		s.log.WarnContext(ctx, "pagamento não publicado, será republicado", "paymentId", p.ID, "error", err)
	}
}
