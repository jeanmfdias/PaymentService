package worker

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"desafio/api/internal/queue"
)

// memoryQueue entrega cada mensagem uma vez e respeita o limite pedido.
type memoryQueue struct {
	mu      sync.Mutex
	pending []queue.Message
	deleted map[string]bool
}

func newQueue(ids ...string) *memoryQueue {
	q := &memoryQueue{deleted: map[string]bool{}}
	for _, id := range ids {
		q.pending = append(q.pending, queue.Message{PaymentID: id})
	}
	return q
}

func (q *memoryQueue) Receive(_ context.Context, limit int) ([]queue.Message, error) {
	q.mu.Lock()
	n := min(limit, len(q.pending))
	out := q.pending[:n]
	q.pending = q.pending[n:]
	q.mu.Unlock()
	if n == 0 {
		time.Sleep(time.Millisecond)
	}
	return out, nil
}

func (q *memoryQueue) Delete(_ context.Context, m queue.Message) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.deleted[m.PaymentID] = true
	return nil
}

type processFunc func(ctx context.Context, id string) error

func (f processFunc) Process(ctx context.Context, id string) error { return f(ctx, id) }

func start(q Queue, p Processor, concurrency int) (stop func(), done chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	done = make(chan struct{})
	c := NewConsumer(slog.New(slog.DiscardHandler), q, p, concurrency, time.Minute)
	go func() { defer close(done); c.Run(ctx) }()
	return cancel, done
}

func wait(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("esperou demais: " + what)
	}
}

func TestSlowPaymentDoesNotBlockOthers(t *testing.T) {
	release, others := make(chan struct{}), make(chan struct{})
	var fast sync.WaitGroup
	fast.Add(5)
	stop, done := start(newQueue("lento", "a", "b", "c", "d", "e"), processFunc(func(_ context.Context, id string) error {
		if id == "lento" {
			<-release
			return nil
		}
		fast.Done()
		return nil
	}), 2)
	go func() { fast.Wait(); close(others) }()
	wait(t, others, "os outros pagamentos ficaram presos atrás do lento")
	close(release)
	stop()
	wait(t, done, "encerramento")
}

func TestShutdownWaitsForRunningPayment(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	q := newQueue("p")
	stop, done := start(q, processFunc(func(ctx context.Context, _ string) error {
		close(started)
		<-release
		return ctx.Err() // o encerramento não pode cancelar o trabalho em curso
	}), 2)
	wait(t, started, "início")
	stop()
	select {
	case <-done:
		t.Fatal("encerrou com um pagamento no meio")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	wait(t, done, "encerramento")
	if !q.deleted["p"] {
		t.Fatal("o pagamento terminou, mas a mensagem não foi apagada")
	}
}

func TestFailedMessageIsKept(t *testing.T) {
	processed := make(chan struct{})
	q := newQueue("falha")
	stop, done := start(q, processFunc(func(context.Context, string) error {
		defer close(processed)
		return errors.New("banco fora do ar")
	}), 1)
	wait(t, processed, "processamento")
	stop()
	wait(t, done, "encerramento")
	if q.deleted["falha"] {
		t.Fatal("mensagem apagada apesar da falha")
	}
}

// lateQueue entrega a mensagem quando o encerramento já começou.
type lateQueue struct {
	*memoryQueue
	waiting, release chan struct{}
}

func (q lateQueue) Receive(ctx context.Context, limit int) ([]queue.Message, error) {
	close(q.waiting)
	<-q.release
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return q.memoryQueue.Receive(ctx, limit)
}

func TestMessageReceivedDuringShutdownIsProcessed(t *testing.T) {
	q := lateQueue{newQueue("p"), make(chan struct{}), make(chan struct{})}
	stop, done := start(q, processFunc(func(context.Context, string) error { return nil }), 1)
	wait(t, q.waiting, "busca")
	stop()
	close(q.release)
	wait(t, done, "encerramento")
	if !q.deleted["p"] {
		t.Fatal("mensagem entregue durante o encerramento foi abandonada")
	}
}
