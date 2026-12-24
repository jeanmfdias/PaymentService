package repository

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"desafio/api/internal/infra"
	"desafio/api/internal/refund"
	"desafio/api/internal/subscription"
	"desafio/api/internal/work"
)

// Limite por partição em cada busca, para uma cheia não atrasar as outras. O
// que sobrar continua vencido e sai na próxima.
const duePageSize = 100

var _ work.DueRepository = (*Payments)(nil)

// workKey acha o item de um pagamento, estorno ou assinatura a partir do id.
func workKey(id string) map[string]types.AttributeValue {
	if paymentID, ok := refund.PaymentIDOf(id); ok {
		return itemKey(paymentPK(paymentID), refundSK(id))
	}
	if strings.HasPrefix(id, subscription.IDPrefix) {
		return itemKey(subscriptionPK(id), metaSK)
	}
	return itemKey(paymentPK(id), metaSK)
}

// workID desfaz workKey: o índice só projeta as chaves.
func workID(pk, sk string) string {
	if id, ok := strings.CutPrefix(sk, refundPrefix); ok {
		return id
	}
	return strings.TrimPrefix(strings.TrimPrefix(pk, paymentPrefix), subscriptionPrefix)
}

// ListDue devolve os vencidos até until, dos mais antigos para os mais novos em
// cada partição. O índice pode estar atrasado: confirme com PostponeDue.
func (r *store) ListDue(ctx context.Context, until time.Time) ([]work.Due, error) {
	var due []work.Due
	for shard := range DueShards {
		in := r.dueQuery(shard, until)
		in.Limit = aws.Int32(duePageSize)
		out, err := r.db.Query(ctx, in)
		if err != nil {
			return nil, fmt.Errorf("buscar trabalho vencido: %w", err)
		}
		for _, raw := range out.Items {
			var item paymentItem
			if err := attributevalue.UnmarshalMap(raw, &item); err != nil {
				return nil, fmt.Errorf("decodificar trabalho vencido: %w", err)
			}
			at, err := parseTime(item.DueSK)
			if err != nil {
				return nil, fmt.Errorf("decodificar vencimento de %s: %w", item.PK, err)
			}
			due = append(due, work.Due{ID: workID(item.PK, item.SK), At: at})
		}
	}
	return due, nil
}

func (r *store) dueQuery(shard int, until time.Time) *dynamodb.QueryInput {
	return &dynamodb.QueryInput{
		TableName:              &r.table,
		IndexName:              aws.String(infra.DueIndex),
		KeyConditionExpression: aws.String(infra.AttrDuePK + " = :pk AND " + infra.AttrDueSK + " <= :until"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":pk": str(dueShardPK(shard)), ":until": str(formatTime(until)),
		},
	}
}

// PostponeDue adia o vencimento, se ele ainda for o que foi lido. Devolve false
// se outra réplica chegou antes ou se o trabalho já não está pendente.
func (r *store) PostponeDue(ctx context.Context, d work.Due, next time.Time) (bool, error) {
	_, err := r.db.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:           &r.table,
		Key:                 workKey(d.ID),
		UpdateExpression:    aws.String("SET " + infra.AttrDueSK + " = :next"),
		ConditionExpression: aws.String(infra.AttrDueSK + " = :current"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":next":    &types.AttributeValueMemberS{Value: formatTime(next)},
			":current": &types.AttributeValueMemberS{Value: formatTime(d.At)},
		},
	})
	if lostRace(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("adiar %s: %w", d.ID, err)
	}
	return true, nil
}
