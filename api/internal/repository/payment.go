// Package repository guarda os domínios na tabela única do DynamoDB.
package repository

import (
	"context"
	"fmt"
	"hash/fnv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"desafio/api/internal/idempotency"
	"desafio/api/internal/infra"
	"desafio/api/internal/payment"
)

const (
	metaSK        = "META"
	paymentPrefix = "PAY#"

	// DueShards divide os pendentes em partições do índice, para que todas as
	// criações não caiam em uma só.
	DueShards = 8

	// Largura fixa: a ordem alfabética é a ordem do tempo.
	timeLayout = "2006-01-02T15:04:05.000Z"
)

// store é o acesso à tabela que os domínios compartilham.
type store struct {
	db    *dynamodb.Client
	table string
}

type Payments struct{ store }

var _ payment.Repository = (*Payments)(nil)

func NewPayments(db *dynamodb.Client, table string) *Payments {
	return &Payments{store{db: db, table: table}}
}

type paymentItem struct {
	PK             string
	SK             string
	DuePK          string `dynamodbav:",omitempty"`
	DueSK          string `dynamodbav:",omitempty"`
	ID             string
	Status         string
	Amount         int64
	Currency       string
	CardToken      string
	CustomerRef    string
	RefundedAmount int64
	// RefundCommitted soma o já estornado e os estornos pendentes. É ele que
	// limita novos pedidos.
	RefundCommitted int64 `dynamodbav:",omitempty"`
	CreatedAt       string
	ConcludedAt     string `dynamodbav:",omitempty"`
	SubscriptionID  string `dynamodbav:",omitempty"`
}

type attemptItem struct {
	PK                string
	SK                string
	ID                string
	Gateway           string
	Status            string
	DeclineCode       string `dynamodbav:",omitempty"`
	ProviderReference string `dynamodbav:",omitempty"`
	CreatedAt         string
	SentAt            string `dynamodbav:",omitempty"`
	Accepted          bool   `dynamodbav:",omitempty"`
}

func paymentPK(id string) string { return paymentPrefix + id }

// attemptSK usa zeros à esquerda para a Query devolver as tentativas em ordem.
func attemptSK(n int) string { return fmt.Sprintf("ATT#%04d", n) }

func duePK(id string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	return dueShardPK(int(h.Sum32() % DueShards))
}

func dueShardPK(shard int) string { return fmt.Sprintf("DUE#%d", shard) }

// Create usa uma transação porque os dois itens só fazem sentido juntos: chave
// sem pagamento prenderia o cliente, e pagamento sem chave permitiria outro.
func (r *Payments) Create(ctx context.Context, p payment.Payment, rec idempotency.Record) (idempotency.Record, error) {
	idem, err := r.putKey(rec)
	if err != nil {
		return idempotency.Record{}, err
	}
	item, err := attributevalue.MarshalMap(toPaymentItem(p))
	if err != nil {
		return idempotency.Record{}, fmt.Errorf("montar item de pagamento: %w", err)
	}
	in := &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		idem,
		r.putNew(item),
	}}

	err = r.transact(ctx, in)
	if cancelledBy(err, 0, "ConditionalCheckFailed") {
		return r.existingKey(ctx, rec)
	}
	if err != nil {
		return idempotency.Record{}, fmt.Errorf("gravar pagamento %s: %w", p.ID, err)
	}
	return rec, nil
}

// Get lê o pagamento e as tentativas em uma única consulta consistente. O limite
// em META deixa de fora os estornos, que ficam depois dele na mesma partição.
func (r *Payments) Get(ctx context.Context, id string) (payment.Payment, error) {
	pages := dynamodb.NewQueryPaginator(r.db, &dynamodb.QueryInput{
		TableName:              &r.table,
		KeyConditionExpression: aws.String("PK = :pk AND SK <= :meta"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":pk": str(paymentPK(id)), ":meta": str(metaSK),
		},
		ConsistentRead: aws.Bool(true),
	})
	var (
		p        payment.Payment
		attempts []payment.Attempt
		found    bool
	)
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return payment.Payment{}, fmt.Errorf("ler pagamento %s: %w", id, err)
		}
		for _, raw := range page.Items {
			sk, _ := raw[infra.AttrSK].(*types.AttributeValueMemberS)
			if sk != nil && sk.Value == metaSK {
				if p, err = decodePayment(raw); err != nil {
					return payment.Payment{}, fmt.Errorf("decodificar pagamento %s: %w", id, err)
				}
				found = true
				continue
			}
			var a attemptItem
			if err := attributevalue.UnmarshalMap(raw, &a); err != nil {
				return payment.Payment{}, fmt.Errorf("decodificar tentativa de %s: %w", id, err)
			}
			createdAt, err := parseTime(a.CreatedAt)
			if err != nil {
				return payment.Payment{}, fmt.Errorf("decodificar tentativa de %s: %w", id, err)
			}
			sentAt := createdAt // tentativas gravadas antes de SentAt existir
			if a.SentAt != "" {
				if sentAt, err = parseTime(a.SentAt); err != nil {
					return payment.Payment{}, fmt.Errorf("decodificar tentativa de %s: %w", id, err)
				}
			}
			attempts = append(attempts, payment.Attempt{ID: a.ID, Number: len(attempts) + 1, Gateway: a.Gateway,
				Status: payment.AttemptStatus(a.Status), DeclineCode: a.DeclineCode,
				ProviderReference: a.ProviderReference, CreatedAt: createdAt, SentAt: sentAt, Accepted: a.Accepted || a.ProviderReference != ""})
		}
	}
	if !found {
		return payment.Payment{}, payment.ErrNotFound
	}
	p.Attempts = attempts
	return p, nil
}

func toPaymentItem(p payment.Payment) paymentItem {
	item := paymentItem{
		PK: paymentPK(p.ID), SK: metaSK, ID: p.ID, Status: string(p.Status), Amount: p.Amount,
		Currency: p.Currency, CardToken: p.CardToken, CustomerRef: p.CustomerRef,
		RefundedAmount: p.RefundedAmount, CreatedAt: formatTime(p.CreatedAt),
		ConcludedAt: formatOptional(p.ConcludedAt), SubscriptionID: p.SubscriptionID,
	}
	if !p.NextActionAt.IsZero() {
		item.DuePK, item.DueSK = duePK(p.ID), formatTime(p.NextActionAt)
	}
	return item
}

func decodePayment(raw map[string]types.AttributeValue) (payment.Payment, error) {
	var item paymentItem
	if err := attributevalue.UnmarshalMap(raw, &item); err != nil {
		return payment.Payment{}, err
	}
	p := payment.Payment{ID: item.ID, Status: payment.StatusAfterRefunds(payment.Status(item.Status), item.Amount, item.RefundedAmount), Amount: item.Amount,
		Currency: item.Currency, CardToken: item.CardToken, CustomerRef: item.CustomerRef,
		RefundedAmount: item.RefundedAmount, SubscriptionID: item.SubscriptionID}
	var err error
	if p.CreatedAt, err = parseTime(item.CreatedAt); err != nil {
		return payment.Payment{}, err
	}
	if p.NextActionAt, err = parseOptional(item.DueSK); err != nil {
		return payment.Payment{}, err
	}
	if p.ConcludedAt, err = parseOptional(item.ConcludedAt); err != nil {
		return payment.Payment{}, err
	}
	return p, nil
}

func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTime(v string) (time.Time, error) { return time.Parse(timeLayout, v) }

// formatOptional e parseOptional tratam a hora zero como atributo ausente.
func formatOptional(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return formatTime(t)
}

func parseOptional(v string) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	return parseTime(v)
}
