package infra

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
)

func localstack(t *testing.T) (context.Context, aws.Config) {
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

// concurrently simula várias réplicas subindo juntas.
func concurrently(t *testing.T, fn func() error) {
	t.Helper()
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := fn(); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
}

func TestEnsureTable(t *testing.T) {
	ctx, cfg := localstack(t)
	db := dynamodb.NewFromConfig(cfg)
	name := fmt.Sprintf("teste-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = db.DeleteTable(context.Background(), &dynamodb.DeleteTableInput{TableName: aws.String(name)})
	})

	concurrently(t, func() error { return EnsureTable(ctx, db, name) })

	put := func(item map[string]dbtypes.AttributeValue) {
		t.Helper()
		if _, err := db.PutItem(ctx, &dynamodb.PutItemInput{TableName: aws.String(name), Item: item}); err != nil {
			t.Fatal(err)
		}
	}
	s := func(v string) dbtypes.AttributeValue { return &dbtypes.AttributeValueMemberS{Value: v} }
	put(map[string]dbtypes.AttributeValue{AttrPK: s("pendente"), AttrSK: s("META"), AttrDuePK: s("DUE"), AttrDueSK: s("2026")})
	put(map[string]dbtypes.AttributeValue{AttrPK: s("concluido"), AttrSK: s("META")})

	out, err := db.Query(ctx, &dynamodb.QueryInput{
		TableName: aws.String(name), IndexName: aws.String(DueIndex),
		KeyConditionExpression:    aws.String(AttrDuePK + " = :pk"),
		ExpressionAttributeValues: map[string]dbtypes.AttributeValue{":pk": s("DUE")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Count != 1 {
		t.Fatalf("índice devolveu %d itens, esperava só o pendente", out.Count)
	}
}

func TestEnsureQueues(t *testing.T) {
	ctx, cfg := localstack(t)
	client := sqs.NewFromConfig(cfg)
	prefix := fmt.Sprintf("teste-%d", time.Now().UnixNano())
	queue, dlq := prefix+".fifo", prefix+"-dlq.fifo"
	t.Cleanup(func() {
		for _, name := range []string{queue, dlq} {
			if out, err := client.GetQueueUrl(context.Background(), &sqs.GetQueueUrlInput{QueueName: aws.String(name)}); err == nil {
				_, _ = client.DeleteQueue(context.Background(), &sqs.DeleteQueueInput{QueueUrl: out.QueueUrl})
			}
		}
	})

	concurrently(t, func() error { _, err := EnsureQueues(ctx, client, queue, dlq); return err })
	queueURL, err := EnsureQueues(ctx, client, queue, dlq)
	if err != nil {
		t.Fatal(err)
	}

	attrs, err := client.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{
		QueueUrl: aws.String(queueURL), AttributeNames: []sqstypes.QueueAttributeName{sqstypes.QueueAttributeNameAll},
	})
	if err != nil {
		t.Fatal(err)
	}
	if attrs.Attributes["FifoQueue"] != "true" || attrs.Attributes["RedrivePolicy"] == "" {
		t.Fatalf("fila deveria ser FIFO e ter DLQ: %v", attrs.Attributes)
	}

	// O mesmo conteúdo com outro id de deduplicação não pode ser descartado,
	// e um grupo em processamento não pode segurar os outros.
	for i, group := range []string{"pay_1", "pay_1", "pay_2"} {
		if _, err := client.SendMessage(ctx, &sqs.SendMessageInput{
			QueueUrl: aws.String(queueURL), MessageBody: aws.String(group), MessageGroupId: aws.String(group),
			MessageDeduplicationId: aws.String(fmt.Sprintf("%s-%d", group, i)),
		}); err != nil {
			t.Fatal(err)
		}
	}
	receive := func() sqstypes.Message {
		t.Helper()
		out, err := client.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{
			QueueUrl: aws.String(queueURL), MaxNumberOfMessages: 1, WaitTimeSeconds: 5,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(out.Messages) != 1 {
			t.Fatalf("recebeu %d mensagens, esperava 1", len(out.Messages))
		}
		return out.Messages[0]
	}
	first := receive()
	second := receive()
	if aws.ToString(first.Body) == aws.ToString(second.Body) {
		t.Fatal("recebeu o mesmo grupo duas vezes enquanto ele estava em processamento")
	}
	for _, m := range []sqstypes.Message{first, second} {
		if _, err := client.DeleteMessage(ctx, &sqs.DeleteMessageInput{QueueUrl: aws.String(queueURL), ReceiptHandle: m.ReceiptHandle}); err != nil {
			t.Fatal(err)
		}
	}
	if body := aws.ToString(receive().Body); body != "pay_1" {
		t.Fatalf("esperava a republicação de pay_1, veio %q", body)
	}
}
