package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"desafio/api/internal/idempotency"
	"desafio/api/internal/infra"
	"desafio/api/internal/payment"
	"desafio/api/internal/subscription"
)

const subscriptionPrefix = "SUB#"

type Subscriptions struct{ store }

var (
	_ subscription.Repository        = (*Subscriptions)(nil)
	_ subscription.ProcessRepository = (*Subscriptions)(nil)
)

func NewSubscriptions(db *dynamodb.Client, table string) *Subscriptions {
	return &Subscriptions{store{db: db, table: table}}
}

type subscriptionItem struct {
	PK              string
	SK              string
	DuePK           string `dynamodbav:",omitempty"`
	DueSK           string `dynamodbav:",omitempty"`
	ID              string
	Status          string
	Amount          int64
	Currency        string
	CardToken       string
	CustomerRef     string
	IntervalDays    int
	NextChargeAt    string `dynamodbav:",omitempty"`
	Cycle           int
	CycleDueAt      string
	FirstDeclinedAt string `dynamodbav:",omitempty"`
	Charging        bool
	RunUntil        string `dynamodbav:",omitempty"`
	CreatedAt       string
	Version         int64
}

type chargeItem struct {
	PK        string
	SK        string
	Cycle     int
	Try       int
	PaymentID string
	DueAt     string
	OpenedAt  string
}

func subscriptionPK(id string) string { return subscriptionPrefix + id }

// chargeSK fica antes de META e em ordem: uma Query traz as cobranças e a
// assinatura.
func chargeSK(cycle, try int) string { return fmt.Sprintf("CHG#%06d#%d", cycle, try) }

func (r *Subscriptions) Create(ctx context.Context, s subscription.Subscription, rec idempotency.Record) (idempotency.Record, error) {
	idem, err := r.putKey(rec)
	if err != nil {
		return idempotency.Record{}, err
	}
	item, err := attributevalue.MarshalMap(toSubscriptionItem(s))
	if err != nil {
		return idempotency.Record{}, fmt.Errorf("montar assinatura: %w", err)
	}
	err = r.transact(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{idem, r.putNew(item)}})
	if cancelledBy(err, 0, "ConditionalCheckFailed") {
		return r.existingKey(ctx, rec)
	}
	if err != nil {
		return idempotency.Record{}, fmt.Errorf("gravar assinatura %s: %w", s.ID, err)
	}
	return rec, nil
}

func (r *Subscriptions) Get(ctx context.Context, id string) (subscription.Subscription, error) {
	pages := dynamodb.NewQueryPaginator(r.db, &dynamodb.QueryInput{
		TableName:                 &r.table,
		KeyConditionExpression:    aws.String("PK = :pk"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":pk": str(subscriptionPK(id))},
		ConsistentRead:            aws.Bool(true),
	})
	var (
		s       subscription.Subscription
		charges []subscription.Charge
		found   bool
	)
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return subscription.Subscription{}, fmt.Errorf("ler assinatura %s: %w", id, err)
		}
		for _, raw := range page.Items {
			sk, _ := raw[infra.AttrSK].(*types.AttributeValueMemberS)
			if sk != nil && sk.Value == metaSK {
				s, err = decodeSubscription(raw)
				found = true
			} else {
				var c subscription.Charge
				c, err = decodeCharge(raw)
				charges = append(charges, c)
			}
			if err != nil {
				return subscription.Subscription{}, fmt.Errorf("decodificar assinatura %s: %w", id, err)
			}
		}
	}
	if !found {
		return subscription.Subscription{}, subscription.ErrNotFound
	}
	s.Charges = charges
	return s, nil
}

func (r *Subscriptions) Update(ctx context.Context, s subscription.Subscription) error {
	put, err := r.replace(s)
	if err != nil {
		return err
	}
	return r.write(ctx, s.ID, put)
}

// OpenCharge usa transação para que o ciclo nunca tenha cobrança sem pagamento,
// nem pagamento que a assinatura não conhece.
func (r *Subscriptions) OpenCharge(ctx context.Context, s subscription.Subscription, c subscription.Charge, p payment.Payment, declined []string) error {
	put, err := r.replace(s)
	if err != nil {
		return err
	}
	charge, err := attributevalue.MarshalMap(chargeItem{PK: subscriptionPK(s.ID), SK: chargeSK(c.Cycle, c.Try),
		Cycle: c.Cycle, Try: c.Try, PaymentID: c.PaymentID, DueAt: formatTime(c.DueAt), OpenedAt: formatTime(c.OpenedAt)})
	if err != nil {
		return fmt.Errorf("montar cobrança de %s: %w", s.ID, err)
	}
	paid, err := attributevalue.MarshalMap(toPaymentItem(p))
	if err != nil {
		return fmt.Errorf("montar pagamento %s: %w", p.ID, err)
	}
	items := []types.TransactWriteItem{put, r.putNew(charge), r.putNew(paid)}
	for _, id := range declined {
		items = append(items, types.TransactWriteItem{ConditionCheck: &types.ConditionCheck{
			TableName: &r.table, Key: itemKey(paymentPK(id), metaSK),
			ConditionExpression:       aws.String("#status = :declined"),
			ExpressionAttributeNames:  map[string]string{"#status": "Status"},
			ExpressionAttributeValues: map[string]types.AttributeValue{":declined": str(string(payment.StatusDeclined))},
		}})
	}
	return r.write(ctx, s.ID, items...)
}

// replace regrava a assinatura inteira, só se ela ainda for a que foi lida.
func (r *Subscriptions) replace(s subscription.Subscription) (types.TransactWriteItem, error) {
	read := s.Version
	s.Version++
	item, err := attributevalue.MarshalMap(toSubscriptionItem(s))
	if err != nil {
		return types.TransactWriteItem{}, fmt.Errorf("montar assinatura %s: %w", s.ID, err)
	}
	return types.TransactWriteItem{Put: &types.Put{
		TableName: &r.table, Item: item, ConditionExpression: aws.String("Version = :read"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":read": &types.AttributeValueMemberN{Value: fmt.Sprint(read)}},
	}}, nil
}

func (r *Subscriptions) write(ctx context.Context, id string, items ...types.TransactWriteItem) error {
	err := r.transact(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: items})
	for i := range items {
		if cancelledBy(err, i, "ConditionalCheckFailed") {
			return subscription.ErrConflict
		}
	}
	if err != nil {
		return fmt.Errorf("gravar assinatura %s: %w", id, err)
	}
	return nil
}

// ListDue lê o mesmo índice do sweeper, mas só devolve assinaturas, e todas: não
// há uma próxima varredura para buscar o que sobrar.
func (r *Subscriptions) ListDue(ctx context.Context, until time.Time) ([]string, error) {
	var ids []string
	for shard := range DueShards {
		pages := dynamodb.NewQueryPaginator(r.db, r.dueQuery(shard, until))
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return nil, fmt.Errorf("buscar assinaturas vencidas: %w", err)
			}
			for _, raw := range page.Items {
				pk, _ := raw[infra.AttrPK].(*types.AttributeValueMemberS)
				if pk == nil {
					return nil, errors.New("item do índice sem PK")
				}
				if id, ok := strings.CutPrefix(pk.Value, subscriptionPrefix); ok {
					ids = append(ids, id)
				}
			}
		}
	}
	return ids, nil
}

func toSubscriptionItem(s subscription.Subscription) subscriptionItem {
	item := subscriptionItem{
		PK: subscriptionPK(s.ID), SK: metaSK, ID: s.ID, Status: string(s.Status), Amount: s.Amount,
		Currency: s.Currency, CardToken: s.CardToken, CustomerRef: s.CustomerRef, IntervalDays: s.IntervalDays,
		NextChargeAt: formatOptional(s.NextChargeAt), Cycle: s.Cycle, CycleDueAt: formatTime(s.CycleDueAt),
		FirstDeclinedAt: formatOptional(s.FirstDeclinedAt), Charging: s.Charging,
		RunUntil: formatOptional(s.RunUntil), CreatedAt: formatTime(s.CreatedAt), Version: s.Version,
	}
	if !s.WakeAt.IsZero() {
		item.DuePK, item.DueSK = duePK(s.ID), formatTime(s.WakeAt)
	}
	return item
}

func decodeSubscription(raw map[string]types.AttributeValue) (subscription.Subscription, error) {
	var item subscriptionItem
	if err := attributevalue.UnmarshalMap(raw, &item); err != nil {
		return subscription.Subscription{}, err
	}
	s := subscription.Subscription{ID: item.ID, Status: subscription.Status(item.Status), Amount: item.Amount,
		Currency: item.Currency, CardToken: item.CardToken, CustomerRef: item.CustomerRef,
		IntervalDays: item.IntervalDays, Cycle: item.Cycle, Charging: item.Charging, Version: item.Version}
	for _, f := range []struct {
		from string
		to   *time.Time
	}{
		{item.NextChargeAt, &s.NextChargeAt}, {item.CycleDueAt, &s.CycleDueAt}, {item.FirstDeclinedAt, &s.FirstDeclinedAt},
		{item.RunUntil, &s.RunUntil}, {item.DueSK, &s.WakeAt}, {item.CreatedAt, &s.CreatedAt},
	} {
		var err error
		if *f.to, err = parseOptional(f.from); err != nil {
			return subscription.Subscription{}, err
		}
	}
	return s, nil
}

func decodeCharge(raw map[string]types.AttributeValue) (subscription.Charge, error) {
	var item chargeItem
	if err := attributevalue.UnmarshalMap(raw, &item); err != nil {
		return subscription.Charge{}, err
	}
	dueAt, err := parseTime(item.DueAt)
	if err != nil {
		return subscription.Charge{}, err
	}
	openedAt, err := parseTime(item.OpenedAt)
	return subscription.Charge{Cycle: item.Cycle, Try: item.Try, PaymentID: item.PaymentID, DueAt: dueAt, OpenedAt: openedAt}, err
}
