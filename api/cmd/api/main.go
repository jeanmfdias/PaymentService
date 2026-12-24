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
	"syscall"
	"time"

	"desafio/api/internal/config"
	"desafio/api/internal/httpapi"
	"desafio/api/internal/infra"
	"desafio/api/internal/payment"
	"desafio/api/internal/queue"
	"desafio/api/internal/repository"
)

const shutdownTimeout = 10 * time.Second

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
	res, err := infra.Setup(ctx, cfg)
	if err != nil {
		return fmt.Errorf("bootstrap: %w", err)
	}
	log.Info("infraestrutura pronta", "table", cfg.TableName, "queue", cfg.PaymentsQueue, "dlq", cfg.PaymentsDLQ)

	payments := payment.NewService(repository.NewPayments(res.DB, cfg.TableName), queue.NewPublisher(res.SQS, res.QueueURL), log)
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
