// Comando api: prepara a tabela e as filas e sobe o servidor HTTP.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/sqs"

	"desafio/api/internal/config"
	"desafio/api/internal/httpapi"
	"desafio/api/internal/infra"
	"desafio/api/internal/payment"
	"desafio/api/internal/queue"
	"desafio/api/internal/repository"
	"desafio/api/internal/worker"
)

const (
	bootstrapTimeout = time.Minute
	shutdownTimeout  = 10 * time.Second
	sweepInterval    = 10 * time.Second
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, log); err != nil {
		log.Error("serviço encerrado com erro", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return fmt.Errorf("configurar aws: %w", err)
	}
	db := dynamodb.NewFromConfig(awsCfg)
	queues := sqs.NewFromConfig(awsCfg)
	queueURL, err := bootstrap(ctx, cfg, db, queues)
	if err != nil {
		return fmt.Errorf("bootstrap: %w", err)
	}
	log.Info("infraestrutura pronta", "table", cfg.TableName, "queue", cfg.PaymentsQueue, "dlq", cfg.PaymentsDLQ)

	payments := payment.NewService(repository.NewPayments(db, cfg.TableName), queue.NewPublisher(queues, queueURL), log)

	// Ao sair, por sinal ou por erro, espera o sweeper terminar o que começou.
	ctx, stop := context.WithCancel(ctx)
	var background sync.WaitGroup
	defer background.Wait()
	defer stop()
	background.Add(1)
	go func() {
		defer background.Done()
		worker.NewSweeper(log, payments, sweepInterval).Run(ctx)
	}()

	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           httpapi.NewRouter(log, payments),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
	}
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	log.Info("servidor no ar", "addr", cfg.HTTPAddr)

	select {
	case err := <-failed:
		return fmt.Errorf("servidor http: %w", err)
	case <-ctx.Done():
	}

	log.Info("encerrando")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("encerrar servidor http: %w", err)
	}
	if err := <-failed; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("servidor http: %w", err)
	}
	return nil
}

func bootstrap(ctx context.Context, cfg config.Config, db *dynamodb.Client, queues *sqs.Client) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, bootstrapTimeout)
	defer cancel()
	if err := infra.EnsureTable(ctx, db, cfg.TableName); err != nil {
		return "", err
	}
	return infra.EnsureQueues(ctx, queues, cfg.PaymentsQueue, cfg.PaymentsDLQ)
}
