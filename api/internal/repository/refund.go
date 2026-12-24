package repository

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"desafio/api/internal/idempotency"
	"desafio/api/internal/refund"
	"desafio/api/internal/work"
)

const (
	// Os dois vêm depois de META, e por isso não entram na leitura do pagamento.
	refundPrefix       = "REF#"
	confirmationPrefix = "PROV#"
)

// Refunds guarda os estornos na partição do pagamento, porque quase toda escrita
// deles também mexe no saldo.
type Refunds struct{ store }

var (
	_ refund.Repository        = (*Refunds)(nil)
	_ refund.LedgerRepository  = (*Refunds)(nil)
	_ refund.ProcessRepository = (*Refunds)(nil)
)

func NewRefunds(db *dynamodb.Client, table string) *Refunds {
	return &Refunds{store{db: db, table: table}}
}

type refundItem struct {
	PK                string
	SK                string
	DuePK             string `dynamodbav:",omitempty"`
	DueSK             string `dynamodbav:",omitempty"`
	ID                string
	PaymentID         string
	Amount            int64
	Status            string
	Gateway           string
	ChargeReference   string
	ProviderReference string `dynamodbav:",omitempty"`
	CreatedAt         string
	SentAt            string   `dynamodbav:",omitempty"`
	KnownNotices      []string `dynamodbav:",omitempty"`
}

// confirmationItem existe para cada estorno do gateway já contado no total.
type confirmationItem struct {
	PK        string
	SK        string
	Reference string
	Amount    int64
	RefundID  string `dynamodbav:",omitempty"` // vazio enquanto não se sabe de quem é, ou se foi feito no painel
	CreatedAt string
}

func refundSK(id string) string { return refundPrefix + id }

func num(v int64) types.AttributeValue {
	return &types.AttributeValueMemberN{Value: strconv.FormatInt(v, 10)}
}

// Create reserva o saldo na mesma transação. A condição compara com um limite já
// calculado porque o DynamoDB não soma dentro de condições. Isso é seguro: o
// valor capturado não muda.
func (r *Refunds) Create(ctx context.Context, rf refund.Refund, rec idempotency.Record, captured int64) (idempotency.Record, error) {
	idem, err := r.putKey(rec)
	if err != nil {
		return idempotency.Record{}, err
	}
	item, err := attributevalue.MarshalMap(refundItem{
		PK: paymentPK(rf.PaymentID), SK: refundSK(rf.ID), DuePK: duePK(rf.ID), DueSK: formatTime(rf.NextActionAt),
		ID: rf.ID, PaymentID: rf.PaymentID, Amount: rf.Amount, Status: string(rf.Status), Gateway: rf.Gateway,
		ChargeReference: rf.ChargeReference, CreatedAt: formatTime(rf.CreatedAt),
	})
	if err != nil {
		return idempotency.Record{}, fmt.Errorf("montar estorno %s: %w", rf.ID, err)
	}
	reserve := r.balance(rf.PaymentID, "SET RefundCommitted = if_not_exists(RefundCommitted, :zero) + :amount",
		"Amount >= :amount AND (attribute_not_exists(RefundCommitted) OR RefundCommitted <= :limit)",
		map[string]types.AttributeValue{":zero": num(0), ":amount": num(rf.Amount), ":limit": num(captured - rf.Amount)})

	in := &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{idem, reserve, r.putNew(item)}}
	err = r.transact(ctx, in)
	// A falta de saldo só vale depois de saber se a chave já existe: um pedido
	// igual pode estar gravando os dois neste instante.
	for try := 1; try < maxTransactionTries && cancelledBy(err, 0, "TransactionConflict"); try++ {
		err = r.transact(ctx, in)
	}
	switch {
	case cancelledBy(err, 0, "ConditionalCheckFailed"):
		return r.existingKey(ctx, rec)
	case cancelledBy(err, 0, "None") && cancelledBy(err, 1, "ConditionalCheckFailed"):
		return idempotency.Record{}, refund.ErrInsufficientBalance
	case err != nil:
		return idempotency.Record{}, fmt.Errorf("gravar estorno %s: %w", rf.ID, err)
	}
	return rec, nil
}

// balance altera o saldo de estornos do pagamento.
func (r *Refunds) balance(paymentID, update, condition string, values map[string]types.AttributeValue) types.TransactWriteItem {
	return types.TransactWriteItem{Update: &types.Update{
		TableName: &r.table, Key: itemKey(paymentPK(paymentID), metaSK),
		UpdateExpression: &update, ConditionExpression: &condition, ExpressionAttributeValues: values,
	}}
}

func (r *Refunds) release(rf refund.Refund) types.TransactWriteItem {
	return r.balance(rf.PaymentID, "SET RefundCommitted = RefundCommitted - :amount", "attribute_exists(PK)",
		map[string]types.AttributeValue{":amount": num(rf.Amount)})
}

func (r *Refunds) Get(ctx context.Context, id string) (refund.Refund, error) {
	out, err := r.db.GetItem(ctx, &dynamodb.GetItemInput{TableName: &r.table, Key: workKey(id), ConsistentRead: aws.Bool(true)})
	if err != nil {
		return refund.Refund{}, fmt.Errorf("ler estorno %s: %w", id, err)
	}
	if out.Item == nil {
		return refund.Refund{}, refund.ErrNotFound
	}
	return decodeRefund(out.Item)
}

func (r *Refunds) ListPending(ctx context.Context, paymentID string) ([]refund.Refund, error) {
	raws, err := r.list(ctx, &dynamodb.QueryInput{
		KeyConditionExpression:   aws.String("PK = :pk AND begins_with(SK, :prefix)"),
		FilterExpression:         aws.String("#status = :processing"),
		ExpressionAttributeNames: map[string]string{"#status": "Status"},
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":pk": str(paymentPK(paymentID)), ":prefix": str(refundPrefix), ":processing": str(string(refund.StatusProcessing)),
		},
	})
	if err != nil {
		return nil, fmt.Errorf("listar estornos de %s: %w", paymentID, err)
	}
	pending := make([]refund.Refund, 0, len(raws))
	for _, raw := range raws {
		rf, err := decodeRefund(raw)
		if err != nil {
			return nil, err
		}
		pending = append(pending, rf)
	}
	return pending, nil
}

func (r *Refunds) Confirm(ctx context.Context, paymentID, refundID string, c refund.Confirmation) error {
	item, err := attributevalue.MarshalMap(confirmationItem{
		PK: paymentPK(paymentID), SK: confirmationPrefix + c.Reference, Reference: c.Reference,
		Amount: c.Amount, RefundID: refundID, CreatedAt: formatTime(c.At),
	})
	if err != nil {
		return fmt.Errorf("montar confirmação de estorno: %w", err)
	}
	total := "SET RefundedAmount = RefundedAmount + :amount"
	values := map[string]types.AttributeValue{":amount": num(c.Amount)}
	items := []types.TransactWriteItem{r.putNew(item)}
	if refundID == "" {
		// Sem dono: não há reserva a converter. Sem limite, porque já aconteceu.
		total += ", RefundCommitted = if_not_exists(RefundCommitted, :zero) + :amount"
		values[":zero"] = num(0)
	} else {
		items = append(items, r.finish(refundID, c))
	}
	items = append(items, r.balance(paymentID, total, "attribute_exists(PK)", values))

	err = r.transact(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: items})
	switch {
	case cancelledBy(err, 0, "ConditionalCheckFailed"):
		return refund.ErrAlreadyRecorded
	case refundID != "" && cancelledBy(err, 1, "ConditionalCheckFailed"):
		return refund.ErrNotPending
	case err != nil:
		return fmt.Errorf("contar estorno %s: %w", c.Reference, err)
	}
	return nil
}

func (r *Refunds) Settle(ctx context.Context, refundID string, c refund.Confirmation) error {
	paymentID, _ := refund.PaymentIDOf(refundID)
	err := r.transact(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		r.finish(refundID, c),
		{Update: &types.Update{
			TableName: &r.table, Key: itemKey(paymentPK(paymentID), confirmationPrefix+c.Reference),
			UpdateExpression:          aws.String("SET RefundID = :refund"),
			ConditionExpression:       aws.String("attribute_exists(PK) AND attribute_not_exists(RefundID)"),
			ExpressionAttributeValues: map[string]types.AttributeValue{":refund": str(refundID)},
		}},
		r.release(refund.Refund{PaymentID: paymentID, Amount: c.Amount}),
	}})
	switch {
	case cancelledBy(err, 0, "ConditionalCheckFailed"):
		return refund.ErrNotPending
	case cancelledBy(err, 1, "ConditionalCheckFailed"):
		return fmt.Errorf("estorno %s: %w", refundID, refund.ErrClaimed)
	case err != nil:
		return fmt.Errorf("concluir estorno %s: %w", refundID, err)
	}
	return nil
}

func (r *Refunds) Finish(ctx context.Context, refundID string, c refund.Confirmation) error {
	paymentID, _ := refund.PaymentIDOf(refundID)
	err := r.transact(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		r.finish(refundID, c),
		r.release(refund.Refund{PaymentID: paymentID, Amount: c.Amount}),
	}})
	if cancelledBy(err, 0, "ConditionalCheckFailed") {
		return refund.ErrNotPending
	}
	if err != nil {
		return fmt.Errorf("concluir estorno %s: %w", refundID, err)
	}
	return nil
}

func (r *Refunds) IsRecorded(ctx context.Context, paymentID, reference string) (bool, error) {
	out, err := r.db.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: &r.table, Key: itemKey(paymentPK(paymentID), confirmationPrefix+reference), ConsistentRead: aws.Bool(true),
	})
	if err != nil {
		return false, fmt.Errorf("ler confirmação %s: %w", reference, err)
	}
	return out.Item != nil, nil
}

func (r *Refunds) ListUnclaimed(ctx context.Context, paymentID string) ([]refund.Confirmation, error) {
	raws, err := r.list(ctx, &dynamodb.QueryInput{
		KeyConditionExpression: aws.String("PK = :pk AND begins_with(SK, :prefix)"),
		FilterExpression:       aws.String("attribute_not_exists(RefundID)"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":pk": str(paymentPK(paymentID)), ":prefix": str(confirmationPrefix),
		},
	})
	if err != nil {
		return nil, fmt.Errorf("listar confirmações de %s: %w", paymentID, err)
	}
	var unclaimed []refund.Confirmation
	for _, raw := range raws {
		var item confirmationItem
		if err := attributevalue.UnmarshalMap(raw, &item); err != nil {
			return nil, fmt.Errorf("decodificar confirmação: %w", err)
		}
		at, err := parseTime(item.CreatedAt)
		if err != nil {
			return nil, fmt.Errorf("decodificar confirmação %s: %w", item.Reference, err)
		}
		unclaimed = append(unclaimed, refund.Confirmation{Reference: item.Reference, Amount: item.Amount, At: at})
	}
	return unclaimed, nil
}

// list lê todas as páginas, sempre com leitura forte: um estorno que faltasse
// aqui mudaria uma decisão sobre dinheiro.
func (r *Refunds) list(ctx context.Context, in *dynamodb.QueryInput) ([]map[string]types.AttributeValue, error) {
	in.TableName, in.ConsistentRead = &r.table, aws.Bool(true)
	var items []map[string]types.AttributeValue
	for pages := dynamodb.NewQueryPaginator(r.db, in); pages.HasMorePages(); {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		items = append(items, page.Items...)
	}
	return items, nil
}

// finish conclui com sucesso. Não exige a posse: a prova é do gateway.
func (r *Refunds) finish(refundID string, c refund.Confirmation) types.TransactWriteItem {
	return types.TransactWriteItem{Update: &types.Update{
		TableName: &r.table, Key: workKey(refundID),
		UpdateExpression:         aws.String("SET #status = :succeeded, ProviderReference = :reference REMOVE LeaseToken, LeaseUntil, DuePK, DueSK"),
		ConditionExpression:      aws.String("#status = :processing"),
		ExpressionAttributeNames: map[string]string{"#status": "Status"},
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":succeeded": str(string(refund.StatusSucceeded)), ":processing": str(string(refund.StatusProcessing)), ":reference": str(c.Reference),
		},
	}}
}

func (r *Refunds) MarkSent(ctx context.Context, lease work.Lease, rf refund.Refund) error {
	known := make([]types.AttributeValue, 0, len(rf.KnownNotices))
	for _, reference := range rf.KnownNotices {
		known = append(known, str(reference))
	}
	return r.updateOwned(ctx, lease, "SET SentAt = :sent, KnownNotices = :known", map[string]types.AttributeValue{
		":sent": str(formatTime(rf.SentAt)), ":known": &types.AttributeValueMemberL{Value: known},
	})
}

func (r *Refunds) Postpone(ctx context.Context, lease work.Lease, rf refund.Refund) error {
	values := map[string]types.AttributeValue{":due": str(formatTime(rf.NextActionAt))}
	if rf.SentAt.IsZero() {
		return r.updateOwned(ctx, lease, "SET DueSK = :due REMOVE LeaseToken, LeaseUntil, SentAt", values)
	}
	values[":sent"] = str(formatTime(rf.SentAt))
	return r.updateOwned(ctx, lease, "SET DueSK = :due, SentAt = :sent REMOVE LeaseToken, LeaseUntil", values)
}

func (r *Refunds) updateOwned(ctx context.Context, lease work.Lease, update string, values map[string]types.AttributeValue) error {
	values[":token"] = str(lease.Token)
	err := r.transact(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{{Update: &types.Update{
		TableName: &r.table, Key: workKey(lease.ID),
		UpdateExpression: &update, ConditionExpression: aws.String("LeaseToken = :token"), ExpressionAttributeValues: values,
	}}}})
	return leaseError(err, "atualizar estorno "+lease.ID)
}

func (r *Refunds) Fail(ctx context.Context, lease work.Lease, rf refund.Refund) error {
	err := r.transact(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		{Update: &types.Update{
			TableName: &r.table, Key: workKey(rf.ID),
			UpdateExpression:         aws.String("SET #status = :failed REMOVE LeaseToken, LeaseUntil, DuePK, DueSK"),
			ConditionExpression:      aws.String("LeaseToken = :token"),
			ExpressionAttributeNames: map[string]string{"#status": "Status"},
			ExpressionAttributeValues: map[string]types.AttributeValue{
				":failed": str(string(refund.StatusFailed)), ":token": str(lease.Token),
			},
		}},
		r.release(rf),
	}})
	return leaseError(err, "recusar estorno "+rf.ID)
}

func decodeRefund(raw map[string]types.AttributeValue) (refund.Refund, error) {
	var item refundItem
	if err := attributevalue.UnmarshalMap(raw, &item); err != nil {
		return refund.Refund{}, fmt.Errorf("decodificar estorno: %w", err)
	}
	rf := refund.Refund{ID: item.ID, PaymentID: item.PaymentID, Amount: item.Amount, Status: refund.Status(item.Status),
		Gateway: item.Gateway, ChargeReference: item.ChargeReference, ProviderReference: item.ProviderReference, KnownNotices: item.KnownNotices}
	var errs []error
	for _, field := range []struct {
		value string
		dst   *time.Time
	}{{item.CreatedAt, &rf.CreatedAt}, {item.SentAt, &rf.SentAt}, {item.DueSK, &rf.NextActionAt}} {
		if field.value == "" {
			continue
		}
		var err error
		*field.dst, err = parseTime(field.value)
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return refund.Refund{}, fmt.Errorf("decodificar estorno %s: %w", rf.ID, err)
	}
	return rf, nil
}
