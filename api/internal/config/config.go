// Package config lê a configuração do serviço das variáveis de ambiente.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Config não guarda endpoint, região nem credenciais da AWS: o SDK já lê
// AWS_ENDPOINT_URL, AWS_REGION e AWS_ACCESS_KEY_ID/AWS_SECRET_ACCESS_KEY.
type Config struct {
	HTTPAddr      string
	TableName     string
	PaymentsQueue string
	PaymentsDLQ   string
	AtlasURL      string
	AtlasKey      string
	// WorkerConcurrency é quantos pagamentos um worker processa ao mesmo tempo.
	WorkerConcurrency int
}

func Load() (Config, error) {
	cfg := Config{
		HTTPAddr:      env("HTTP_ADDR", ":8080"),
		TableName:     env("DYNAMODB_TABLE", "payments"),
		PaymentsQueue: env("PAYMENTS_QUEUE", "payments.fifo"),
		PaymentsDLQ:   env("PAYMENTS_DLQ", "payments-dlq.fifo"),
		AtlasURL:      env("ATLAS_URL", "http://localhost:9090"),
		AtlasKey:      os.Getenv("ATLAS_KEY"),
	}
	// A SQS exige o sufixo em filas FIFO, e a DLQ de uma FIFO também é FIFO.
	for _, name := range []string{cfg.PaymentsQueue, cfg.PaymentsDLQ} {
		if !strings.HasSuffix(name, ".fifo") {
			return Config{}, fmt.Errorf("fila %q deve terminar em .fifo", name)
		}
	}
	var err error
	if cfg.WorkerConcurrency, err = strconv.Atoi(env("WORKER_CONCURRENCY", "20")); err != nil || cfg.WorkerConcurrency < 1 {
		return Config{}, fmt.Errorf("WORKER_CONCURRENCY deve ser um inteiro positivo")
	}
	return cfg, nil
}

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}
