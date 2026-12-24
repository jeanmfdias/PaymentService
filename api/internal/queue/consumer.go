package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
)

const (
	// Curto porque o encerramento espera a busca em andamento: somado ao tempo
	// de um processamento, precisa caber no stop_grace_period do worker (45 s).
	receiveWaitSeconds = 5
	receiveTimeout     = 8 * time.Second
)

// Message é uma mensagem recebida: o id de um pagamento ou estorno, e o Receipt,
// que serve para apagá-la.
type Message struct {
	ID      string
	Receipt string
}

type Consumer struct {
	client *sqs.Client
	url    string
	log    *slog.Logger
}

func NewConsumer(client *sqs.Client, url string, log *slog.Logger) *Consumer {
	return &Consumer{client: client, url: url, log: log}
}

// Receive espera alguns segundos por até limit mensagens (no máximo 10).
func (c *Consumer) Receive(ctx context.Context, limit int) ([]Message, error) {
	ctx, cancel := context.WithTimeout(ctx, receiveTimeout)
	defer cancel()
	out, err := c.client.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{
		QueueUrl: &c.url, MaxNumberOfMessages: int32(limit), WaitTimeSeconds: receiveWaitSeconds,
	})
	if err != nil {
		return nil, fmt.Errorf("receber mensagens: %w", err)
	}
	messages := make([]Message, 0, len(out.Messages))
	for _, m := range out.Messages {
		var body WorkMessage
		if err := json.Unmarshal([]byte(aws.ToString(m.Body)), &body); err != nil || (body.PaymentID == "") == (body.RefundID == "") {
			// Sem apagar: depois de algumas entregas a SQS a leva para a DLQ.
			c.log.ErrorContext(ctx, "mensagem ilegível", "messageId", aws.ToString(m.MessageId))
			continue
		}
		messages = append(messages, Message{ID: body.PaymentID + body.RefundID, Receipt: aws.ToString(m.ReceiptHandle)})
	}
	return messages, nil
}

func (c *Consumer) Delete(ctx context.Context, m Message) error {
	if _, err := c.client.DeleteMessage(ctx, &sqs.DeleteMessageInput{QueueUrl: &c.url, ReceiptHandle: &m.Receipt}); err != nil {
		return fmt.Errorf("apagar mensagem de %s: %w", m.ID, err)
	}
	return nil
}
