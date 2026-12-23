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

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/sqs"

	"desafio/api/internal/config"
	"desafio/api/internal/httpapi"
	"desafio/api/internal/infra"
)

const (
	bootstrapTimeout = time.Minute
	shutdownTimeout  = 10 * time.Second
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
	if err := bootstrap(ctx, cfg); err != nil {
		return fmt.Errorf("bootstrap: %w", err)
	}
	log.Info("infraestrutura pronta", "table", cfg.TableName, "queue", cfg.PaymentsQueue, "dlq", cfg.PaymentsDLQ)

	srv := &http.Server{Addr: cfg.HTTPAddr, Handler: httpapi.NewRouter(), ReadHeaderTimeout: 5 * time.Second}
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

func bootstrap(ctx context.Context, cfg config.Config) error {
	ctx, cancel := context.WithTimeout(ctx, bootstrapTimeout)
	defer cancel()
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return fmt.Errorf("configurar aws: %w", err)
	}
	if err := infra.EnsureTable(ctx, dynamodb.NewFromConfig(awsCfg), cfg.TableName); err != nil {
		return err
	}
	_, err = infra.EnsureQueues(ctx, sqs.NewFromConfig(awsCfg), cfg.PaymentsQueue, cfg.PaymentsDLQ)
	return err
}
