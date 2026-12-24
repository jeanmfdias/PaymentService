package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"desafio/api/internal/idempotency"
)

type idempotencyItem struct {
	PK          string
	SK          string
	Scope       string
	Key         string
	RequestHash string
	ResourceID  string
	CreatedAt   string
}

func idempotencyPK(scope, key string) string { return "IDEM#" + scope + "#" + key }

// putNew grava um item só se ele ainda não existir.
func (r *store) putNew(item map[string]types.AttributeValue) types.TransactWriteItem {
	return types.TransactWriteItem{Put: &types.Put{
		TableName: &r.table, Item: item, ConditionExpression: aws.String("attribute_not_exists(PK)"),
	}}
}

// putKey monta a escrita da chave, para ir na mesma transação do recurso.
func (r *store) putKey(rec idempotency.Record) (types.TransactWriteItem, error) {
	item, err := attributevalue.MarshalMap(idempotencyItem{
		PK: idempotencyPK(rec.Scope, rec.Key), SK: metaSK, Scope: rec.Scope, Key: rec.Key,
		RequestHash: rec.RequestHash, ResourceID: rec.ResourceID, CreatedAt: formatTime(rec.CreatedAt),
	})
	if err != nil {
		return types.TransactWriteItem{}, fmt.Errorf("montar item de idempotência: %w", err)
	}
	return r.putNew(item), nil
}

// existingKey lê o registro que venceu a corrida contra rec.
func (r *store) existingKey(ctx context.Context, rec idempotency.Record) (idempotency.Record, error) {
	out, err := r.db.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: &r.table, Key: itemKey(idempotencyPK(rec.Scope, rec.Key), metaSK),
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
