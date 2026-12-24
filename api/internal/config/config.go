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
	// Gateways na ordem da cascata.
	Gateways []Gateway
	// WebhookSecrets tem ATLAS_WEBHOOK_SECRET, por exemplo, em "atlas". Independe
	// da cascata: um gateway fora dela ainda avisa sobre cobranças antigas.
	WebhookSecrets map[string]string
	// WorkerConcurrency é quantos pagamentos um worker processa ao mesmo tempo.
	WorkerConcurrency int
	// RunRenewals liga a rota POST /internal/run-renewals.
	RunRenewals bool
}

// Gateway é a configuração de um gateway: ATLAS_URL e ATLAS_KEY, por exemplo.
type Gateway struct {
	Name string
	URL  string
	Key  string
}

func Load() (Config, error) {
	cfg := Config{
		HTTPAddr:      env("HTTP_ADDR", ":8080"),
		TableName:     env("DYNAMODB_TABLE", "payments"),
		PaymentsQueue: env("PAYMENTS_QUEUE", "payments.fifo"),
		PaymentsDLQ:   env("PAYMENTS_DLQ", "payments-dlq.fifo"),
	}
	// A SQS exige o sufixo em filas FIFO, e a DLQ de uma FIFO também é FIFO.
	for _, name := range []string{cfg.PaymentsQueue, cfg.PaymentsDLQ} {
		if !strings.HasSuffix(name, ".fifo") {
			return Config{}, fmt.Errorf("fila %q deve terminar em .fifo", name)
		}
	}
	for _, name := range strings.Split(env("GATEWAY_ORDER", "atlas,boreal"), ",") {
		name = strings.TrimSpace(name)
		prefix := strings.ToUpper(name)
		cfg.Gateways = append(cfg.Gateways, Gateway{Name: name, URL: os.Getenv(prefix + "_URL"), Key: os.Getenv(prefix + "_KEY")})
	}
	cfg.WebhookSecrets = map[string]string{
		"atlas":  os.Getenv("ATLAS_WEBHOOK_SECRET"),
		"boreal": os.Getenv("BOREAL_WEBHOOK_SECRET"),
	}
	var err error
	if cfg.WorkerConcurrency, err = strconv.Atoi(env("WORKER_CONCURRENCY", "20")); err != nil || cfg.WorkerConcurrency < 1 {
		return Config{}, fmt.Errorf("WORKER_CONCURRENCY deve ser um inteiro positivo")
	}
	if cfg.RunRenewals, err = strconv.ParseBool(env("RUN_RENEWALS_ENABLED", "false")); err != nil {
		return Config{}, fmt.Errorf("RUN_RENEWALS_ENABLED deve ser true ou false")
	}
	return cfg, nil
}

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}
