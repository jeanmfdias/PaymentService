// Package queue troca mensagens de trabalho pela SQS.
package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sqs"

	"desafio/api/internal/refund"
	"desafio/api/internal/subscription"
	"desafio/api/internal/work"
)

// WorkMessage leva só o id do pagamento, do estorno ou da assinatura: o estado é sempre lido no
// banco, e o cardToken não passa pela fila.
type WorkMessage struct {
	PaymentID      string `json:"paymentId,omitempty"`
	RefundID       string `json:"refundId,omitempty"`
	SubscriptionID string `json:"subscriptionId,omitempty"`
}

func newMessage(id string) WorkMessage {
	if strings.HasPrefix(id, refund.IDPrefix) {
		return WorkMessage{RefundID: id}
	}
	if strings.HasPrefix(id, subscription.IDPrefix) {
		return WorkMessage{SubscriptionID: id}
	}
	return WorkMessage{PaymentID: id}
}

// id é falso se a mensagem não tiver exatamente um id.
func (m WorkMessage) id() (string, bool) {
	id := m.PaymentID + m.RefundID + m.SubscriptionID
	return id, id != "" && (id == m.PaymentID || id == m.RefundID || id == m.SubscriptionID)
}

type Publisher struct {
	client *sqs.Client
	url    string
}

var _ work.Publisher = (*Publisher)(nil)

func NewPublisher(client *sqs.Client, url string) *Publisher {
	return &Publisher{client: client, url: url}
}

// Publish usa um grupo por pagamento, estorno ou assinatura, para que um lento não segure os outros.
// O id de deduplicação inclui o vencimento: repetir o mesmo envio não duplica a
// mensagem, mas a republicação, que tem outro vencimento, não é descartada.
func (p *Publisher) Publish(ctx context.Context, due work.Due) error {
	body, err := json.Marshal(newMessage(due.ID))
	if err != nil {
		return fmt.Errorf("montar mensagem de %s: %w", due.ID, err)
	}
	_, err = p.client.SendMessage(ctx, &sqs.SendMessageInput{
		QueueUrl:               &p.url,
		MessageBody:            aws.String(string(body)),
		MessageGroupId:         aws.String(due.ID),
		MessageDeduplicationId: aws.String(fmt.Sprintf("%s-%d", due.ID, due.At.UnixMilli())),
	})
	if err != nil {
		return fmt.Errorf("publicar %s: %w", due.ID, err)
	}
	return nil
}
