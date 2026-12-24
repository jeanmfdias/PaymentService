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

	"desafio/api/internal/infra"
	"desafio/api/internal/payment"
)

// Limite por partição em cada busca, para uma cheia não atrasar as outras. O
// que sobrar continua vencido e sai na próxima.
const duePageSize = 100

// ListDue devolve os vencidos até until, dos mais antigos para os mais novos em
// cada partição. O índice pode estar atrasado: confirme com PostponeDue.
func (r *Payments) ListDue(ctx context.Context, until time.Time) ([]payment.Due, error) {
	var due []payment.Due
	for shard := range DueShards {
		out, err := r.db.Query(ctx, &dynamodb.QueryInput{
			TableName:              &r.table,
			IndexName:              aws.String(infra.DueIndex),
			KeyConditionExpression: aws.String(infra.AttrDuePK + " = :pk AND " + infra.AttrDueSK + " <= :until"),
			ExpressionAttributeValues: map[string]types.AttributeValue{
				":pk":    &types.AttributeValueMemberS{Value: dueShardPK(shard)},
				":until": &types.AttributeValueMemberS{Value: formatTime(until)},
			},
			Limit: aws.Int32(duePageSize),
		})
		if err != nil {
			return nil, fmt.Errorf("buscar pagamentos vencidos: %w", err)
		}
		for _, raw := range out.Items {
			var item paymentItem
			if err := attributevalue.UnmarshalMap(raw, &item); err != nil {
				return nil, fmt.Errorf("decodificar pagamento vencido: %w", err)
			}
			at, err := parseTime(item.DueSK)
			if err != nil {
				return nil, fmt.Errorf("decodificar vencimento de %s: %w", item.PK, err)
			}
			due = append(due, payment.Due{PaymentID: strings.TrimPrefix(item.PK, paymentPrefix), At: at})
		}
	}
	return due, nil
}

// PostponeDue adia o vencimento, se ele ainda for o que foi lido. Devolve false
// se outra réplica chegou antes ou se o pagamento já não está pendente.
func (r *Payments) PostponeDue(ctx context.Context, d payment.Due, next time.Time) (bool, error) {
	_, err := r.db.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName: &r.table,
		Key: map[string]types.AttributeValue{
			infra.AttrPK: &types.AttributeValueMemberS{Value: paymentPK(d.PaymentID)},
			infra.AttrSK: &types.AttributeValueMemberS{Value: metaSK},
		},
		UpdateExpression:    aws.String("SET " + infra.AttrDueSK + " = :next"),
		ConditionExpression: aws.String(infra.AttrDueSK + " = :current"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":next":    &types.AttributeValueMemberS{Value: formatTime(next)},
			":current": &types.AttributeValueMemberS{Value: formatTime(d.At)},
		},
	})
	var lost *types.ConditionalCheckFailedException
	if errors.As(err, &lost) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("adiar pagamento %s: %w", d.PaymentID, err)
	}
	return true, nil
}
