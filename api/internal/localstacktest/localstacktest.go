// Package localstacktest liga os testes ao LocalStack.
package localstacktest

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
)

// Config pula o teste se o LocalStack não estiver configurado.
func Config(t *testing.T) (context.Context, aws.Config) {
	t.Helper()
	if os.Getenv("AWS_ENDPOINT_URL") == "" {
		t.Skip("precisa do LocalStack: docker compose run --rm testes")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return ctx, cfg
}

// TableName devolve um nome exclusivo e apaga a tabela no fim do teste.
func TableName(t *testing.T, db *dynamodb.Client) string {
	t.Helper()
	name := fmt.Sprintf("teste-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = db.DeleteTable(context.Background(), &dynamodb.DeleteTableInput{TableName: aws.String(name)})
	})
	return name
}
