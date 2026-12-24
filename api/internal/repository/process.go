package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"desafio/api/internal/payment"
	"desafio/api/internal/work"
)

var _ payment.ProcessRepository = (*Payments)(nil)

// claimable: há trabalho pendente e nenhum worker com a posse.
const claimable = "attribute_exists(DueSK) AND (attribute_not_exists(LeaseUntil) OR LeaseUntil < :now)"

func str(v string) types.AttributeValue { return &types.AttributeValueMemberS{Value: v} }

func itemKey(pk, sk string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"PK": str(pk), "SK": str(sk)}
}

// Claim só vale para trabalho pendente: os concluídos não têm DueSK.
func (r *store) Claim(ctx context.Context, lease work.Lease, now time.Time) (bool, error) {
	_, err := r.db.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:           &r.table,
		Key:                 workKey(lease.ID),
		UpdateExpression:    aws.String("SET LeaseToken = :token, LeaseUntil = :until, DueSK = :until"),
		ConditionExpression: aws.String(claimable),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":token": str(lease.Token), ":until": str(formatTime(lease.Until)), ":now": str(formatTime(now)),
		},
	})
	if lostRace(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("tomar posse de %s: %w", lease.ID, err)
	}
	return true, nil
}

// StartAttempt usa transação para que só o dono da posse abra a tentativa, e
// para que a troca de gateway não tenha estado intermediário.
func (r *Payments) StartAttempt(ctx context.Context, lease work.Lease, previous *payment.Attempt, a payment.Attempt) error {
	item, err := attributevalue.MarshalMap(attemptItem{
		PK: paymentPK(lease.ID), SK: attemptSK(a.Number), ID: a.ID, Gateway: a.Gateway,
		Status: string(a.Status), CreatedAt: formatTime(a.CreatedAt),
		SentAt: formatTime(a.SentAt),
	})
	if err != nil {
		return fmt.Errorf("montar tentativa %s: %w", a.ID, err)
	}
	items := []types.TransactWriteItem{
		r.ownedBy(lease),
		{Put: &types.Put{TableName: &r.table, Item: item, ConditionExpression: aws.String("attribute_not_exists(PK)")}},
	}
	if previous != nil {
		items = append(items, r.updateAttempt(lease.ID, *previous))
	}
	err = r.transact(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: items})
	return leaseError(err, "gravar tentativa "+a.ID)
}

// RecordResend também exige a posse: quem a perdeu não reenvia.
func (r *Payments) RecordResend(ctx context.Context, lease work.Lease, a payment.Attempt) error {
	err := r.transact(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		r.ownedBy(lease),
		{Update: &types.Update{
			TableName: &r.table, Key: itemKey(paymentPK(lease.ID), attemptSK(a.Number)),
			UpdateExpression:          aws.String("SET SentAt = :sent"),
			ConditionExpression:       aws.String("attribute_exists(PK)"),
			ExpressionAttributeValues: map[string]types.AttributeValue{":sent": str(formatTime(a.SentAt))},
		}},
	}})
	return leaseError(err, "registrar reenvio de "+a.ID)
}

// ownedBy cancela a transação se a posse não for mais de lease.
func (r *store) ownedBy(lease work.Lease) types.TransactWriteItem {
	return types.TransactWriteItem{ConditionCheck: &types.ConditionCheck{
		TableName: &r.table, Key: workKey(lease.ID),
		ConditionExpression:       aws.String("LeaseToken = :token"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":token": str(lease.Token)},
	}}
}

// SaveOutcome usa transação para que pagamento e tentativa nunca se contradigam.
func (r *Payments) SaveOutcome(ctx context.Context, lease work.Lease, p payment.Payment, a payment.Attempt) error {
	update := "SET #status = :status, DueSK = :due REMOVE LeaseToken, LeaseUntil"
	values := map[string]types.AttributeValue{":status": str(string(p.Status)), ":token": str(lease.Token)}
	if p.NextActionAt.IsZero() {
		update = "SET #status = :status, ConcludedAt = :concluded REMOVE LeaseToken, LeaseUntil, DuePK, DueSK"
		values[":concluded"] = str(formatTime(p.ConcludedAt))
	} else {
		values[":due"] = str(formatTime(p.NextActionAt))
	}
	err := r.transact(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		{Update: &types.Update{
			TableName: &r.table, Key: itemKey(paymentPK(p.ID), metaSK),
			UpdateExpression: &update, ConditionExpression: aws.String("LeaseToken = :token"),
			ExpressionAttributeNames:  map[string]string{"#status": "Status"}, // palavra reservada
			ExpressionAttributeValues: values,
		}},
		r.updateAttempt(p.ID, a),
	}})
	return leaseError(err, "gravar resultado de "+a.ID)
}

// ConfirmCapture aceita pagamento em aberto ou recusado: o cliente foi cobrado, e
// isso vale mais do que o que sabíamos. Um capturado não muda mais por aqui.
func (r *Payments) ConfirmCapture(ctx context.Context, p payment.Payment, a payment.Attempt, wake time.Time) (bool, error) {
	items := []types.TransactWriteItem{
		{Update: &types.Update{
			TableName: &r.table, Key: itemKey(paymentPK(p.ID), metaSK),
			UpdateExpression:         aws.String("SET #status = :captured REMOVE LeaseToken, LeaseUntil, DuePK, DueSK"),
			ConditionExpression:      aws.String("attribute_exists(PK) AND #status <> :captured"),
			ExpressionAttributeNames: map[string]string{"#status": "Status"},
			ExpressionAttributeValues: map[string]types.AttributeValue{
				":captured": str(string(payment.StatusCaptured)),
			},
		}},
		r.updateAttempt(p.ID, a),
	}
	if p.SubscriptionID != "" {
		items = append(items, r.wakeSubscription(p.SubscriptionID, wake))
	}
	err := r.transact(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: items})
	if cancelledBy(err, 0, "ConditionalCheckFailed") {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("confirmar cobrança %s: %w", a.ID, err)
	}
	return true, nil
}

// wakeSubscription põe a assinatura no índice de pendências. Mudar Version faz
// quem a leu antes da captura ler de novo, em vez de apagar o vencimento.
func (r *Payments) wakeSubscription(id string, at time.Time) types.TransactWriteItem {
	return types.TransactWriteItem{Update: &types.Update{
		TableName: &r.table, Key: workKey(id),
		UpdateExpression:    aws.String("SET DuePK = :shard, DueSK = :at ADD Version :one"),
		ConditionExpression: aws.String("attribute_exists(PK)"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":shard": str(duePK(id)), ":at": str(formatTime(at)), ":one": &types.AttributeValueMemberN{Value: "1"},
		},
	}}
}

func (r *store) Hasten(ctx context.Context, id string, now, next time.Time) (bool, error) {
	_, err := r.db.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:           &r.table,
		Key:                 workKey(id),
		UpdateExpression:    aws.String("SET DueSK = :next"),
		ConditionExpression: aws.String(claimable),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":next": str(formatTime(next)), ":now": str(formatTime(now)),
		},
	})
	if lostRace(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("antecipar %s: %w", id, err)
	}
	return true, nil
}

// updateAttempt grava o resultado conhecido de uma tentativa.
func (r *Payments) updateAttempt(paymentID string, a payment.Attempt) types.TransactWriteItem {
	return types.TransactWriteItem{Update: &types.Update{
		TableName: &r.table, Key: itemKey(paymentPK(paymentID), attemptSK(a.Number)),
		UpdateExpression:         aws.String("SET #status = :status, DeclineCode = :code, ProviderReference = :reference, Accepted = :accepted"),
		ConditionExpression:      aws.String("attribute_exists(PK)"),
		ExpressionAttributeNames: map[string]string{"#status": "Status"},
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":status": str(string(a.Status)), ":code": str(a.DeclineCode), ":reference": str(a.ProviderReference),
			":accepted": &types.AttributeValueMemberBOOL{Value: a.Accepted},
		},
	}}
}

func leaseError(err error, action string) error {
	if cancelledBy(err, 0, "ConditionalCheckFailed") {
		return fmt.Errorf("%s: %w", action, work.ErrLeaseLost)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", action, err)
	}
	return nil
}

// lostRace diz se um UpdateItem perdeu para outra escrita: a condição falhou,
// ou havia uma transação em andamento no mesmo pagamento.
func lostRace(err error) bool {
	var condition *types.ConditionalCheckFailedException
	var conflict *types.TransactionConflictException
	return errors.As(err, &condition) || errors.As(err, &conflict)
}
