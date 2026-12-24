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
	"desafio/api/internal/logging"
	"desafio/api/internal/payment"
	"desafio/api/internal/queue"
	"desafio/api/internal/refund"
	"desafio/api/internal/repository"
	"desafio/api/internal/subscription"
	"desafio/api/internal/webhook"
)

const shutdownTimeout = 10 * time.Second

func main() {
	log := logging.New(os.Stdout, os.Getenv("LOG_FILE"))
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
	verifiers, err := webhook.NewVerifiers(cfg.WebhookSecrets)
	if err != nil {
		return err
	}
	res, err := infra.Setup(ctx, cfg)
	if err != nil {
		return fmt.Errorf("bootstrap: %w", err)
	}
	log.Info("infraestrutura pronta", "table", cfg.TableName, "queue", cfg.PaymentsQueue, "dlq", cfg.PaymentsDLQ)

	publisher := queue.NewPublisher(res.SQS, res.QueueURL)
	paymentRepo := repository.NewPayments(res.DB, cfg.TableName)
	payments := payment.NewService(paymentRepo, publisher, log)
	subscriptionRepo := repository.NewSubscriptions(res.DB, cfg.TableName)
	refundRepo := repository.NewRefunds(res.DB, cfg.TableName)
	services := httpapi.Services{
		Payments:      payments,
		Refunds:       refund.NewService(refundRepo, payments, publisher, log),
		Webhooks:      webhook.NewService(verifiers, payments, refund.NewLedger(refundRepo, log), log),
		Subscriptions: subscription.NewService(subscriptionRepo, publisher, log),
	}
	if cfg.RunRenewals {
		services.Renewals = subscription.NewProcessor(subscriptionRepo, paymentRepo, publisher, log)
		log.Warn("rota /internal/run-renewals ligada: ela cobra assinaturas antes da hora")
	}
	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           httpapi.NewRouter(log, services),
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
