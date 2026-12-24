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
)

var _ payment.ProcessRepository = (*Payments)(nil)

func str(v string) types.AttributeValue { return &types.AttributeValueMemberS{Value: v} }

func itemKey(pk, sk string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"PK": str(pk), "SK": str(sk)}
}

// Claim só vale para pagamento pendente: os concluídos não têm DueSK.
func (r *Payments) Claim(ctx context.Context, lease payment.Lease, now time.Time) (bool, error) {
	_, err := r.db.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:           &r.table,
		Key:                 itemKey(paymentPK(lease.PaymentID), metaSK),
		UpdateExpression:    aws.String("SET LeaseToken = :token, LeaseUntil = :until, DueSK = :until"),
		ConditionExpression: aws.String("attribute_exists(DueSK) AND (attribute_not_exists(LeaseUntil) OR LeaseUntil < :now)"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":token": str(lease.Token), ":until": str(formatTime(lease.Until)), ":now": str(formatTime(now)),
		},
	})
	if lostRace(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("tomar posse do pagamento %s: %w", lease.PaymentID, err)
	}
	return true, nil
}

// StartAttempt usa transação para que só o dono da posse abra a tentativa.
func (r *Payments) StartAttempt(ctx context.Context, lease payment.Lease, a payment.Attempt) error {
	item, err := attributevalue.MarshalMap(attemptItem{
		PK: paymentPK(lease.PaymentID), SK: attemptSK(a.Number), ID: a.ID, Gateway: a.Gateway,
		Status: string(a.Status), CreatedAt: formatTime(a.CreatedAt),
		SentAt: formatTime(a.SentAt),
	})
	if err != nil {
		return fmt.Errorf("montar tentativa %s: %w", a.ID, err)
	}
	err = r.transact(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		r.ownedBy(lease),
		{Put: &types.Put{TableName: &r.table, Item: item, ConditionExpression: aws.String("attribute_not_exists(PK)")}},
	}})
	return leaseError(err, "gravar tentativa "+a.ID)
}

// RecordResend também exige a posse: quem a perdeu não reenvia.
func (r *Payments) RecordResend(ctx context.Context, lease payment.Lease, a payment.Attempt) error {
	err := r.transact(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		r.ownedBy(lease),
		{Update: &types.Update{
			TableName: &r.table, Key: itemKey(paymentPK(lease.PaymentID), attemptSK(a.Number)),
			UpdateExpression:          aws.String("SET SentAt = :sent"),
			ConditionExpression:       aws.String("attribute_exists(PK)"),
			ExpressionAttributeValues: map[string]types.AttributeValue{":sent": str(formatTime(a.SentAt))},
		}},
	}})
	return leaseError(err, "registrar reenvio de "+a.ID)
}

// ownedBy cancela a transação se a posse não for mais de lease.
func (r *Payments) ownedBy(lease payment.Lease) types.TransactWriteItem {
	return types.TransactWriteItem{ConditionCheck: &types.ConditionCheck{
		TableName: &r.table, Key: itemKey(paymentPK(lease.PaymentID), metaSK),
		ConditionExpression:       aws.String("LeaseToken = :token"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":token": str(lease.Token)},
	}}
}

// SaveOutcome usa transação para que pagamento e tentativa nunca se contradigam.
func (r *Payments) SaveOutcome(ctx context.Context, lease payment.Lease, p payment.Payment, a payment.Attempt) error {
	update := "SET #status = :status REMOVE LeaseToken, LeaseUntil, DuePK, DueSK"
	values := map[string]types.AttributeValue{":status": str(string(p.Status)), ":token": str(lease.Token)}
	if !p.NextActionAt.IsZero() {
		update = "SET #status = :status, DueSK = :due REMOVE LeaseToken, LeaseUntil"
		values[":due"] = str(formatTime(p.NextActionAt))
	}
	status := map[string]string{"#status": "Status"} // palavra reservada

	err := r.transact(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		{Update: &types.Update{
			TableName: &r.table, Key: itemKey(paymentPK(p.ID), metaSK),
			UpdateExpression: &update, ConditionExpression: aws.String("LeaseToken = :token"),
			ExpressionAttributeNames: status, ExpressionAttributeValues: values,
		}},
		{Update: &types.Update{
			TableName: &r.table, Key: itemKey(paymentPK(p.ID), attemptSK(a.Number)),
			UpdateExpression:         aws.String("SET #status = :status, DeclineCode = :code, ProviderReference = :reference"),
			ConditionExpression:      aws.String("attribute_exists(PK)"),
			ExpressionAttributeNames: status,
			ExpressionAttributeValues: map[string]types.AttributeValue{
				":status": str(string(a.Status)), ":code": str(a.DeclineCode), ":reference": str(a.ProviderReference),
			},
		}},
	}})
	return leaseError(err, "gravar resultado de "+a.ID)
}

func leaseError(err error, action string) error {
	if cancelledBy(err, 0, "ConditionalCheckFailed") {
		return fmt.Errorf("%s: %w", action, payment.ErrLeaseLost)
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
