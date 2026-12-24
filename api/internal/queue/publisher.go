// Package queue troca mensagens de pagamento pela SQS.
package queue

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sqs"

	"desafio/api/internal/payment"
)

// PaymentMessage leva só o id: o estado é sempre lido no banco, e o cardToken
// não passa pela fila.
type PaymentMessage struct {
	PaymentID string `json:"paymentId"`
}

type Publisher struct {
	client *sqs.Client
	url    string
}

var _ payment.Publisher = (*Publisher)(nil)

func NewPublisher(client *sqs.Client, url string) *Publisher {
	return &Publisher{client: client, url: url}
}

// Publish usa um grupo por pagamento, para que um lento não segure os outros.
// O id de deduplicação inclui o vencimento: repetir o mesmo envio não duplica a
// mensagem, mas a republicação, que tem outro vencimento, não é descartada.
func (p *Publisher) Publish(ctx context.Context, due payment.Due) error {
	body, err := json.Marshal(PaymentMessage{PaymentID: due.PaymentID})
	if err != nil {
		return fmt.Errorf("montar mensagem do pagamento %s: %w", due.PaymentID, err)
	}
	_, err = p.client.SendMessage(ctx, &sqs.SendMessageInput{
		QueueUrl:               &p.url,
		MessageBody:            aws.String(string(body)),
		MessageGroupId:         aws.String(due.PaymentID),
		MessageDeduplicationId: aws.String(fmt.Sprintf("%s-%d", due.PaymentID, due.At.UnixMilli())),
	})
	if err != nil {
		return fmt.Errorf("publicar pagamento %s: %w", due.PaymentID, err)
	}
	return nil
}
