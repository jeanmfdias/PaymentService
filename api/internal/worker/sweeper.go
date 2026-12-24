// Package worker contém os processos de fundo. Aqui fica só a mecânica de
// execução: as regras estão nos pacotes de domínio.
package worker

import (
	"context"
	"log/slog"
	"time"
)

// Redispatcher devolve à fila os pagamentos vencidos.
type Redispatcher interface {
	RedispatchDue(ctx context.Context, now time.Time) (int, error)
}

type Sweeper struct {
	log      *slog.Logger
	payments Redispatcher
	interval time.Duration
}

func NewSweeper(log *slog.Logger, payments Redispatcher, interval time.Duration) *Sweeper {
	return &Sweeper{log: log, payments: payments, interval: interval}
}

// Run varre ao iniciar e depois a cada intervalo, até ctx ser cancelado. Uma
// falha é registrada e a próxima varredura tenta de novo.
func (s *Sweeper) Run(ctx context.Context) {
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		published, err := s.payments.RedispatchDue(ctx, time.Now())
		if published > 0 {
			s.log.InfoContext(ctx, "pagamentos parados republicados", "count", published)
		}
		if err != nil && ctx.Err() == nil {
			s.log.ErrorContext(ctx, "varredura interrompida", "error", err)
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}
