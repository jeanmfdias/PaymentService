package infra

import (
	"context"
	"fmt"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/sqs"

	"desafio/api/internal/config"
)

const setupTimeout = time.Minute

// Resources são os recursos da AWS prontos para uso.
type Resources struct {
	DB       *dynamodb.Client
	SQS      *sqs.Client
	QueueURL string
}

// Setup conecta e garante que a tabela e as filas existem. A API e o worker
// chamam ao subir, em qualquer ordem.
func Setup(ctx context.Context, cfg config.Config) (Resources, error) {
	ctx, cancel := context.WithTimeout(ctx, setupTimeout)
	defer cancel()
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return Resources{}, fmt.Errorf("configurar aws: %w", err)
	}
	res := Resources{DB: dynamodb.NewFromConfig(awsCfg), SQS: sqs.NewFromConfig(awsCfg)}
	if err := EnsureTable(ctx, res.DB, cfg.TableName); err != nil {
		return Resources{}, err
	}
	if res.QueueURL, err = EnsureQueues(ctx, res.SQS, cfg.PaymentsQueue, cfg.PaymentsDLQ); err != nil {
		return Resources{}, err
	}
	return res, nil
}
