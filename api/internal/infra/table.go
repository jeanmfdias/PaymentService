// Package infra cria a tabela e as filas de que o serviço precisa.
// Todas as funções podem rodar de novo, ou em várias réplicas ao mesmo tempo.
package infra

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// Chaves da tabela única e do índice de pendências.
const (
	AttrPK = "PK"
	AttrSK = "SK"

	// DueIndex é esparso: só os itens com trabalho pendente têm DuePK e DueSK.
	// Ele permite achar pagamentos parados com Query, sem Scan.
	DueIndex  = "due-index"
	AttrDuePK = "DuePK"
	AttrDueSK = "DueSK"
)

const tableReadyTimeout = 30 * time.Second

// EnsureTable cria a tabela, se não existir, e espera ela ficar ativa.
func EnsureTable(ctx context.Context, db *dynamodb.Client, name string) error {
	_, err := db.CreateTable(ctx, &dynamodb.CreateTableInput{
		TableName:   aws.String(name),
		BillingMode: types.BillingModePayPerRequest,
		AttributeDefinitions: []types.AttributeDefinition{
			stringAttr(AttrPK), stringAttr(AttrSK), stringAttr(AttrDuePK), stringAttr(AttrDueSK),
		},
		KeySchema: keySchema(AttrPK, AttrSK),
		GlobalSecondaryIndexes: []types.GlobalSecondaryIndex{{
			IndexName: aws.String(DueIndex),
			KeySchema: keySchema(AttrDuePK, AttrDueSK),
			// A leitura do índice pode estar atrasada: ele só aponta o
			// candidato, e o estado real é lido na tabela.
			Projection: &types.Projection{ProjectionType: types.ProjectionTypeKeysOnly},
		}},
	})
	var exists *types.ResourceInUseException
	if err != nil && !errors.As(err, &exists) {
		return fmt.Errorf("criar tabela %s: %w", name, err)
	}

	waiter := dynamodb.NewTableExistsWaiter(db, func(o *dynamodb.TableExistsWaiterOptions) {
		o.MinDelay = 200 * time.Millisecond
		o.MaxDelay = 2 * time.Second
	})
	if err := waiter.Wait(ctx, &dynamodb.DescribeTableInput{TableName: aws.String(name)}, tableReadyTimeout); err != nil {
		return fmt.Errorf("esperar tabela %s: %w", name, err)
	}
	return nil
}

func stringAttr(name string) types.AttributeDefinition {
	return types.AttributeDefinition{AttributeName: aws.String(name), AttributeType: types.ScalarAttributeTypeS}
}

func keySchema(hash, sort string) []types.KeySchemaElement {
	return []types.KeySchemaElement{
		{AttributeName: aws.String(hash), KeyType: types.KeyTypeHash},
		{AttributeName: aws.String(sort), KeyType: types.KeyTypeRange},
	}
}
