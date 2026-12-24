package repository

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"desafio/api/internal/idempotency"
	"desafio/api/internal/infra"
	"desafio/api/internal/localstacktest"
	"desafio/api/internal/payment"
	"desafio/api/internal/work"
)

const simultaneous = 50

var quiet = slog.New(slog.DiscardHandler)

var input = payment.CreateInput{Amount: 1050, Currency: "USD", CardToken: "tok_ok", CustomerRef: "cli_123"}

func setup(t *testing.T) (context.Context, *Payments) {
	t.Helper()
	ctx, cfg := localstacktest.Config(t)
	db := dynamodb.NewFromConfig(cfg)
	table := localstacktest.TableName(t, db)
	if err := infra.EnsureTable(ctx, db, table); err != nil {
		t.Fatal(err)
	}
	return ctx, NewPayments(db, table)
}

type nopPublisher struct{}

func (nopPublisher) Publish(context.Context, work.Due) error { return nil }

type result struct {
	payment payment.Payment
	err     error
}

// createTogether solta todas as chamadas no mesmo instante, cada uma com seu
// próprio Service, como se fossem réplicas diferentes.
func createTogether(ctx context.Context, repo *Payments, key string, in func(i int) payment.CreateInput) []result {
	results := make([]result, simultaneous)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			p, err := payment.NewService(repo, nopPublisher{}, slog.New(slog.DiscardHandler)).Create(ctx, key, in(i))
			results[i] = result{p, err}
		}()
	}
	close(start)
	wg.Wait()
	return results
}

// storedPayments confere a tabela inteira. Scan só é usado aqui, no teste.
func storedPayments(ctx context.Context, t *testing.T, repo *Payments) int {
	t.Helper()
	out, err := repo.db.Scan(ctx, &dynamodb.ScanInput{
		TableName: &repo.table, ConsistentRead: aws.Bool(true),
		FilterExpression:          aws.String("begins_with(PK, :p)"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":p": &types.AttributeValueMemberS{Value: "PAY#"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return int(out.Count)
}

func TestSimultaneousSameKeyCreatesOnePayment(t *testing.T) {
	ctx, repo := setup(t)
	results := createTogether(ctx, repo, "k", func(int) payment.CreateInput { return input })
	for _, r := range results {
		if r.err != nil {
			t.Fatal(r.err)
		}
		if r.payment.ID != results[0].payment.ID {
			t.Fatalf("ids diferentes para a mesma chave: %s e %s", r.payment.ID, results[0].payment.ID)
		}
	}
	if n := storedPayments(ctx, t, repo); n != 1 {
		t.Fatalf("%d pagamentos gravados, esperava 1", n)
	}
}

func TestSimultaneousSameKeyDifferentBodies(t *testing.T) {
	ctx, repo := setup(t)
	results := createTogether(ctx, repo, "k", func(i int) payment.CreateInput {
		in := input
		in.Amount += int64(i)
		return in
	})
	accepted := 0
	for _, r := range results {
		switch {
		case r.err == nil:
			accepted++
		case !errors.Is(r.err, idempotency.ErrKeyReused):
			t.Fatal(r.err)
		}
	}
	if accepted != 1 {
		t.Fatalf("%d pedidos aceitos, esperava 1", accepted)
	}
	if n := storedPayments(ctx, t, repo); n != 1 {
		t.Fatalf("%d pagamentos gravados, esperava 1", n)
	}
}

func TestIdempotencyKeyReplay(t *testing.T) {
	ctx, repo := setup(t)
	svc := payment.NewService(repo, nopPublisher{}, slog.New(slog.DiscardHandler))
	created, err := svc.Create(ctx, "k", input)
	if err != nil {
		t.Fatal(err)
	}

	replayed, err := svc.Create(ctx, "k", input)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(created, replayed) {
		t.Fatalf("repetição devolveu %+v, esperava %+v", replayed, created)
	}

	changes := map[string]func(*payment.CreateInput){
		"amount":      func(in *payment.CreateInput) { in.Amount++ },
		"currency":    func(in *payment.CreateInput) { in.Currency = "BRL" },
		"cardToken":   func(in *payment.CreateInput) { in.CardToken = "tok_roubado" },
		"customerRef": func(in *payment.CreateInput) { in.CustomerRef = "cli_456" },
	}
	for field, change := range changes {
		in := input
		change(&in)
		if _, err := svc.Create(ctx, "k", in); !errors.Is(err, idempotency.ErrKeyReused) {
			t.Errorf("%s diferente: erro = %v, esperava ErrKeyReused", field, err)
		}
	}

	other, err := svc.Create(ctx, "k2", input)
	if err != nil {
		t.Fatal(err)
	}
	if other.ID == created.ID {
		t.Fatal("chaves diferentes devolveram o mesmo pagamento")
	}
}

// Um pagamento nasce pendente no índice: é o que permite recuperá-lo se o
// processo morrer antes de publicar na fila.
func TestCreatedPaymentIsDue(t *testing.T) {
	ctx, repo := setup(t)
	p, err := payment.NewService(repo, nopPublisher{}, slog.New(slog.DiscardHandler)).Create(ctx, "k", input)
	if err != nil {
		t.Fatal(err)
	}
	query := func(until string) int32 {
		t.Helper()
		out, err := repo.db.Query(ctx, &dynamodb.QueryInput{
			TableName: &repo.table, IndexName: aws.String(infra.DueIndex),
			KeyConditionExpression: aws.String("DuePK = :pk AND DueSK <= :until"),
			ExpressionAttributeValues: map[string]types.AttributeValue{
				":pk":    &types.AttributeValueMemberS{Value: duePK(p.ID)},
				":until": &types.AttributeValueMemberS{Value: until},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return out.Count
	}
	if n := query(formatTime(p.CreatedAt)); n != 0 {
		t.Fatalf("pagamento já vencido na criação")
	}
	if n := query(formatTime(p.NextActionAt)); n != 1 {
		t.Fatalf("índice devolveu %d pagamentos vencidos, esperava 1", n)
	}
}

func TestGet(t *testing.T) {
	ctx, repo := setup(t)
	if _, err := repo.Get(ctx, "pay_nao_existe"); !errors.Is(err, payment.ErrNotFound) {
		t.Fatalf("erro = %v, esperava ErrNotFound", err)
	}

	p, err := payment.NewService(repo, nopPublisher{}, slog.New(slog.DiscardHandler)).Create(ctx, "k", input)
	if err != nil {
		t.Fatal(err)
	}
	// Fora de ordem, e com mais de nove para exercitar os zeros à esquerda.
	for n := 11; n >= 1; n-- {
		item, err := attributevalue.MarshalMap(attemptItem{PK: paymentPK(p.ID), SK: attemptSK(n), ID: fmt.Sprintf("att_%d", n), Gateway: "atlas", CreatedAt: formatTime(p.CreatedAt)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := repo.db.PutItem(ctx, &dynamodb.PutItemInput{TableName: &repo.table, Item: item}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := repo.Get(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Attempts) != 11 {
		t.Fatalf("%d tentativas, esperava 11", len(got.Attempts))
	}
	for i, a := range got.Attempts {
		if want := fmt.Sprintf("att_%d", i+1); a.ID != want {
			t.Fatalf("tentativa %d = %s, esperava %s", i, a.ID, want)
		}
	}
	got.Attempts = nil
	if !reflect.DeepEqual(got, p) {
		t.Fatalf("leu %+v, esperava %+v", got, p)
	}
}
