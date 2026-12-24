// Comando worker: consome a fila de pagamentos, estornos e assinaturas e republica
// os que venceram.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"desafio/api/internal/config"
	"desafio/api/internal/gateway"
	"desafio/api/internal/infra"
	"desafio/api/internal/logging"
	"desafio/api/internal/payment"
	"desafio/api/internal/queue"
	"desafio/api/internal/refund"
	"desafio/api/internal/repository"
	"desafio/api/internal/subscription"
	"desafio/api/internal/work"
	"desafio/api/internal/worker"
)

const sweepInterval = 10 * time.Second

func main() {
	log := logging.New(os.Stdout, os.Getenv("LOG_FILE"))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, log); err != nil {
		log.Error("worker encerrado com erro", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	cascade, refunders, err := gateway.New(cfg.Gateways)
	if err != nil {
		return fmt.Errorf("configurar gateways: %w", err)
	}
	res, err := infra.Setup(ctx, cfg)
	if err != nil {
		return fmt.Errorf("bootstrap: %w", err)
	}

	repo := repository.NewPayments(res.DB, cfg.TableName)
	refundRepo := repository.NewRefunds(res.DB, cfg.TableName)
	publisher := queue.NewPublisher(res.SQS, res.QueueURL)
	router := worker.Router{
		payment.IDPrefix:      payment.NewProcessor(repo, cascade, publisher, log),
		refund.IDPrefix:       refund.NewProcessor(refundRepo, refund.NewLedger(refundRepo, log), refunders, log),
		subscription.IDPrefix: subscription.NewProcessor(repository.NewSubscriptions(res.DB, cfg.TableName), repo, publisher, log),
	}
	consumer := worker.NewConsumer(log, queue.NewConsumer(res.SQS, res.QueueURL, log), router, cfg.WorkerConcurrency, work.ProcessTimeout)
	sweeper := worker.NewSweeper(log, work.NewRedispatcher(repo, publisher), sweepInterval)

	log.Info("worker no ar", "queue", cfg.PaymentsQueue, "concurrency", cfg.WorkerConcurrency)
	var running sync.WaitGroup
	for _, loop := range []func(context.Context){consumer.Run, sweeper.Run} {
		running.Add(1)
		go func() {
			defer running.Done()
			loop(ctx)
		}()
	}
	running.Wait()
	log.Info("worker encerrado")
	return nil
}
