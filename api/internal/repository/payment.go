// Package repository guarda os domínios na tabela única do DynamoDB.
package repository

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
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

	maxTransactionTries = 10

	// Largura fixa: a ordem alfabética é a ordem do tempo.
	timeLayout = "2006-01-02T15:04:05.000Z"
)

type Payments struct {
	db    *dynamodb.Client
	table string
}

var _ payment.Repository = (*Payments)(nil)

func NewPayments(db *dynamodb.Client, table string) *Payments {
	return &Payments{db: db, table: table}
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
	CreatedAt      string
}

type attemptItem struct {
	PK                string
	SK                string
	ID                string
	Gateway           string
	Status            string
	DeclineCode       string `dynamodbav:",omitempty"`
	ProviderReference string `dynamodbav:",omitempty"`
}

type idempotencyItem struct {
	PK          string
	SK          string
	Scope       string
	Key         string
	RequestHash string
	ResourceID  string
	CreatedAt   string
}

func paymentPK(id string) string { return paymentPrefix + id }

// attemptSK usa zeros à esquerda para a Query devolver as tentativas em ordem.
func attemptSK(n int) string { return fmt.Sprintf("ATT#%04d", n) }

func idempotencyPK(scope, key string) string { return "IDEM#" + scope + "#" + key }

func duePK(id string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	return dueShardPK(int(h.Sum32() % DueShards))
}

func dueShardPK(shard int) string { return fmt.Sprintf("DUE#%d", shard) }

// Create usa uma transação porque os dois itens só fazem sentido juntos: chave
// sem pagamento prenderia o cliente, e pagamento sem chave permitiria outro.
func (r *Payments) Create(ctx context.Context, p payment.Payment, rec idempotency.Record) (idempotency.Record, error) {
	idem, err := attributevalue.MarshalMap(idempotencyItem{
		PK: idempotencyPK(rec.Scope, rec.Key), SK: metaSK, Scope: rec.Scope, Key: rec.Key,
		RequestHash: rec.RequestHash, ResourceID: rec.ResourceID, CreatedAt: formatTime(rec.CreatedAt),
	})
	if err != nil {
		return idempotency.Record{}, fmt.Errorf("montar item de idempotência: %w", err)
	}
	item, err := attributevalue.MarshalMap(toPaymentItem(p))
	if err != nil {
		return idempotency.Record{}, fmt.Errorf("montar item de pagamento: %w", err)
	}
	notExists := aws.String("attribute_not_exists(" + infra.AttrPK + ")")
	in := &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		{Put: &types.Put{TableName: &r.table, Item: idem, ConditionExpression: notExists}},
		{Put: &types.Put{TableName: &r.table, Item: item, ConditionExpression: notExists}},
	}}

	for try := 1; ; try++ {
		_, err = r.db.TransactWriteItems(ctx, in)
		if err == nil {
			return rec, nil
		}
		if cancelledBy(err, 0, "ConditionalCheckFailed") {
			return r.getIdempotency(ctx, rec.Scope, rec.Key)
		}
		// Outra transação está gravando a mesma chave e ainda não terminou. O
		// SDK não repete este erro sozinho.
		if !cancelledBy(err, 0, "TransactionConflict") || try == maxTransactionTries {
			return idempotency.Record{}, fmt.Errorf("gravar pagamento %s: %w", p.ID, err)
		}
		select {
		case <-ctx.Done():
			return idempotency.Record{}, ctx.Err()
		case <-time.After(time.Duration(try)*10*time.Millisecond + rand.N(20*time.Millisecond)):
		}
	}
}

// cancelledBy diz se a transação foi cancelada por code no item de índice i.
func cancelledBy(err error, i int, code string) bool {
	var cancelled *types.TransactionCanceledException
	return errors.As(err, &cancelled) && i < len(cancelled.CancellationReasons) &&
		aws.ToString(cancelled.CancellationReasons[i].Code) == code
}

func (r *Payments) getIdempotency(ctx context.Context, scope, key string) (idempotency.Record, error) {
	out, err := r.db.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: &r.table,
		Key: map[string]types.AttributeValue{
			infra.AttrPK: &types.AttributeValueMemberS{Value: idempotencyPK(scope, key)},
			infra.AttrSK: &types.AttributeValueMemberS{Value: metaSK},
		},
		// Sem isto, quem perdeu a corrida poderia não enxergar o vencedor.
		ConsistentRead: aws.Bool(true),
	})
	if err != nil {
		return idempotency.Record{}, fmt.Errorf("ler chave de idempotência: %w", err)
	}
	if out.Item == nil {
		return idempotency.Record{}, errors.New("chave de idempotência sumiu depois do conflito")
	}
	var item idempotencyItem
	if err := attributevalue.UnmarshalMap(out.Item, &item); err != nil {
		return idempotency.Record{}, fmt.Errorf("decodificar chave de idempotência: %w", err)
	}
	createdAt, err := parseTime(item.CreatedAt)
	if err != nil {
		return idempotency.Record{}, err
	}
	return idempotency.Record{Scope: item.Scope, Key: item.Key, RequestHash: item.RequestHash,
		ResourceID: item.ResourceID, CreatedAt: createdAt}, nil
}

// Get lê o pagamento e as tentativas em uma única consulta consistente.
func (r *Payments) Get(ctx context.Context, id string) (payment.Payment, error) {
	pages := dynamodb.NewQueryPaginator(r.db, &dynamodb.QueryInput{
		TableName:              &r.table,
		KeyConditionExpression: aws.String(infra.AttrPK + " = :pk"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":pk": &types.AttributeValueMemberS{Value: paymentPK(id)},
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
			attempts = append(attempts, payment.Attempt{ID: a.ID, Gateway: a.Gateway, Status: a.Status,
				DeclineCode: a.DeclineCode, ProviderReference: a.ProviderReference})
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
	p := payment.Payment{ID: item.ID, Status: payment.Status(item.Status), Amount: item.Amount,
		Currency: item.Currency, CardToken: item.CardToken, CustomerRef: item.CustomerRef,
		RefundedAmount: item.RefundedAmount}
	var err error
	if p.CreatedAt, err = parseTime(item.CreatedAt); err != nil {
		return payment.Payment{}, err
	}
	if item.DueSK != "" {
		if p.NextActionAt, err = parseTime(item.DueSK); err != nil {
			return payment.Payment{}, err
		}
	}
	return p, nil
}

func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTime(v string) (time.Time, error) { return time.Parse(timeLayout, v) }
