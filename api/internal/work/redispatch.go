package work

import (
	"context"
	"fmt"
	"time"
)

// Prazo para o trabalho republicado avançar antes de vencer de novo. Fica acima
// do visibility timeout da fila (60 s), para não duplicar mensagens que ainda
// estão em processamento.
const redispatchDelay = 2 * time.Minute

type DueRepository interface {
	// ListDue devolve candidatos vencidos até until. Pode estar atrasada.
	ListDue(ctx context.Context, until time.Time) ([]Due, error)
	// PostponeDue muda o vencimento para next só se ele ainda for d.At, e diz
	// se conseguiu.
	PostponeDue(ctx context.Context, d Due, next time.Time) (bool, error)
}

type Redispatcher struct {
	repo      DueRepository
	publisher Publisher
}

func NewRedispatcher(repo DueRepository, publisher Publisher) *Redispatcher {
	return &Redispatcher{repo: repo, publisher: publisher}
}

// RedispatchDue devolve à fila o que venceu até now e diz quantos publicou.
// Várias réplicas podem rodar juntas.
//
// O vencimento é adiado antes de publicar. Só uma réplica consegue adiá-lo, e
// se ela morrer antes de publicar o trabalho apenas vence de novo.
func (r *Redispatcher) RedispatchDue(ctx context.Context, now time.Time) (int, error) {
	due, err := r.repo.ListDue(ctx, now)
	if err != nil {
		return 0, err
	}
	next := now.UTC().Truncate(time.Millisecond).Add(redispatchDelay)
	published := 0
	for _, d := range due {
		if ctx.Err() != nil {
			return published, nil // encerrando: o resto continua vencido
		}
		ok, err := r.redispatch(ctx, d, next)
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

func (r *Redispatcher) redispatch(ctx context.Context, d Due, next time.Time) (bool, error) {
	// Um encerramento não deve cortar entre adiar e publicar.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*publishTimeout)
	defer cancel()
	claimed, err := r.repo.PostponeDue(ctx, d, next)
	if err != nil {
		return false, err
	}
	if !claimed {
		return false, nil
	}
	if err := r.publisher.Publish(ctx, Due{ID: d.ID, At: next}); err != nil {
		return false, fmt.Errorf("republicar: %w", err)
	}
	return true, nil
}
