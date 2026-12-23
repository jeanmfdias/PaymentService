package infra

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"
)

const (
	// Deve superar o pior caso de um processamento: dois gateways com timeout
	// de 5 s cada, mais as consultas e as escritas no banco.
	visibilityTimeoutSeconds = "60"
	longPollingSeconds       = "20"
	dlqRetentionSeconds      = "1209600" // 14 dias, o máximo da SQS
	maxReceiveCount          = "5"
)

// EnsureQueues cria a fila FIFO de pagamentos e a DLQ, e devolve a URL da
// principal. Falha se a fila já existir com outra configuração.
func EnsureQueues(ctx context.Context, client *sqs.Client, queue, dlq string) (string, error) {
	dlqURL, err := createFIFO(ctx, client, dlq, map[string]string{
		string(types.QueueAttributeNameMessageRetentionPeriod): dlqRetentionSeconds,
	})
	if err != nil {
		return "", err
	}
	attrs, err := client.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{
		QueueUrl:       aws.String(dlqURL),
		AttributeNames: []types.QueueAttributeName{types.QueueAttributeNameQueueArn},
	})
	if err != nil {
		return "", fmt.Errorf("ler ARN da fila %s: %w", dlq, err)
	}
	redrive, err := json.Marshal(map[string]string{
		"deadLetterTargetArn": attrs.Attributes[string(types.QueueAttributeNameQueueArn)],
		"maxReceiveCount":     maxReceiveCount,
	})
	if err != nil {
		return "", fmt.Errorf("montar redrive da fila %s: %w", queue, err)
	}
	return createFIFO(ctx, client, queue, map[string]string{
		string(types.QueueAttributeNameVisibilityTimeout):             visibilityTimeoutSeconds,
		string(types.QueueAttributeNameReceiveMessageWaitTimeSeconds): longPollingSeconds,
		string(types.QueueAttributeNameRedrivePolicy):                 string(redrive),
	})
}

func createFIFO(ctx context.Context, client *sqs.Client, name string, attrs map[string]string) (string, error) {
	attrs[string(types.QueueAttributeNameFifoQueue)] = "true"
	// Sem deduplicação por conteúdo: a SQS descartaria em silêncio, por 5
	// minutos, a republicação de um pagamento parado. Quem publica informa o id.
	attrs[string(types.QueueAttributeNameContentBasedDeduplication)] = "false"
	out, err := client.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String(name), Attributes: attrs})
	if err != nil {
		return "", fmt.Errorf("criar fila %s: %w", name, err)
	}
	return aws.ToString(out.QueueUrl), nil
}
