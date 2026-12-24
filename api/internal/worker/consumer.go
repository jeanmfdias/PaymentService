package worker

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"desafio/api/internal/queue"
)

const (
	maxBatch   = 10 // limite da SQS
	retryDelay = time.Second
)

type Queue interface {
	Receive(ctx context.Context, limit int) ([]queue.Message, error)
	Delete(ctx context.Context, m queue.Message) error
}

type Processor interface {
	Process(ctx context.Context, id string) error
}

// Router escolhe o Processor pelo prefixo do id: "pay_", "ref_" ou "sub_".
type Router map[string]Processor

func (r Router) Process(ctx context.Context, id string) error {
	for prefix, p := range r {
		if strings.HasPrefix(id, prefix) {
			return p.Process(ctx, id)
		}
	}
	return fmt.Errorf("nenhum processador para %q", id)
}

// Consumer processa cada mensagem em sua goroutine, com um limite de vagas. Só
// busca o que cabe nas vagas livres: um pagamento lento ocupa uma, e nenhuma
// mensagem gasta o visibility timeout esperando.
type Consumer struct {
	log       *slog.Logger
	queue     Queue
	processor Processor
	slots     chan struct{}
	timeout   time.Duration
}

func NewConsumer(log *slog.Logger, q Queue, p Processor, concurrency int, timeout time.Duration) *Consumer {
	return &Consumer{log: log, queue: q, processor: p, slots: make(chan struct{}, concurrency), timeout: timeout}
}

// Run consome até ctx ser cancelado e só volta quando o que já começou terminar.
func (c *Consumer) Run(ctx context.Context) {
	var running sync.WaitGroup
	defer running.Wait()
	for {
		free := c.acquire(ctx)
		if free == 0 {
			return
		}
		// Sem cancelar no encerramento: a SQS pode já ter entregado mensagens a
		// uma busca abandonada, e elas ficariam presas até o visibility timeout.
		messages, err := c.queue.Receive(context.WithoutCancel(ctx), free)
		if err != nil && ctx.Err() == nil {
			c.log.ErrorContext(ctx, "falha ao receber da fila", "error", err)
			select {
			case <-ctx.Done():
			case <-time.After(retryDelay):
			}
		}
		for range free - len(messages) {
			<-c.slots
		}
		for _, m := range messages {
			running.Add(1)
			go func() {
				defer running.Done()
				defer func() { <-c.slots }()
				c.handle(ctx, m)
			}()
		}
	}
}

// acquire espera uma vaga e pega as outras que já estiverem livres. Devolve 0
// se for hora de encerrar.
func (c *Consumer) acquire(ctx context.Context) int {
	if ctx.Err() != nil {
		return 0
	}
	select {
	case <-ctx.Done():
		return 0
	case c.slots <- struct{}{}:
	}
	for n := 1; n < maxBatch; n++ {
		select {
		case c.slots <- struct{}{}:
		default:
			return n
		}
	}
	return maxBatch
}

func (c *Consumer) handle(ctx context.Context, m queue.Message) {
	// Encerrar o processo não interrompe uma cobrança no meio.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.timeout)
	defer cancel()
	if err := c.processor.Process(ctx, m.ID); err != nil {
		// Sem apagar: a mensagem volta depois do visibility timeout.
		c.log.ErrorContext(ctx, "falha ao processar", "id", m.ID, "error", err)
		return
	}
	if err := c.queue.Delete(ctx, m); err != nil {
		c.log.WarnContext(ctx, "mensagem processada, mas não apagada", "id", m.ID, "error", err)
	}
}
