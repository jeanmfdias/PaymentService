// Package localstacktest liga os testes ao LocalStack.
package localstacktest

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
)

// Config pula o teste se o LocalStack não estiver configurado.
func Config(t *testing.T) (context.Context, aws.Config) {
	t.Helper()
	if os.Getenv("AWS_ENDPOINT_URL") == "" {
		t.Skip("precisa do LocalStack: docker compose run --rm testes")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return ctx, cfg
}

// TableName devolve um nome exclusivo e apaga a tabela no fim do teste.
func TableName(t *testing.T, db *dynamodb.Client) string {
	t.Helper()
	name := fmt.Sprintf("teste-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = db.DeleteTable(context.Background(), &dynamodb.DeleteTableInput{TableName: aws.String(name)})
	})
	return name
}

// QueueNames devolve nomes exclusivos para uma fila FIFO e sua DLQ, e apaga as
// duas no fim do teste.
func QueueNames(t *testing.T, client *sqs.Client) (queue, dlq string) {
	t.Helper()
	prefix := fmt.Sprintf("teste-%d", time.Now().UnixNano())
	queue, dlq = prefix+".fifo", prefix+"-dlq.fifo"
	t.Cleanup(func() {
		for _, name := range []string{queue, dlq} {
			if out, err := client.GetQueueUrl(context.Background(), &sqs.GetQueueUrlInput{QueueName: aws.String(name)}); err == nil {
				_, _ = client.DeleteQueue(context.Background(), &sqs.DeleteQueueInput{QueueUrl: out.QueueUrl})
			}
		}
	})
	return queue, dlq
}
