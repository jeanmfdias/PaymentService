package payment_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"

	"desafio/api/internal/infra"
	"desafio/api/internal/localstacktest"
	"desafio/api/internal/payment"
	"desafio/api/internal/queue"
	"desafio/api/internal/repository"
	"desafio/api/internal/work"
)

var (
	input = payment.CreateInput{Amount: 1050, Currency: "USD", CardToken: "tok_ok", CustomerRef: "cli_123"}
	quiet = slog.New(slog.DiscardHandler)
)

// recorder conta publicações e pode simular a fila fora do ar, que para o banco
// é igual a morrer antes de publicar.
type recorder struct {
	mu    sync.Mutex
	down  bool
	count map[string]int
}

func (r *recorder) Publish(_ context.Context, d work.Due) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.down {
		return errors.New("fila fora do ar")
	}
	if r.count == nil {
		r.count = map[string]int{}
	}
	r.count[d.ID]++
	return nil
}

func newRepository(t *testing.T) (context.Context, aws.Config, *repository.Payments) {
	t.Helper()
	ctx, cfg := localstacktest.Config(t)
	db := dynamodb.NewFromConfig(cfg)
	table := localstacktest.TableName(t, db)
	if err := infra.EnsureTable(ctx, db, table); err != nil {
		t.Fatal(err)
	}
	return ctx, cfg, repository.NewPayments(db, table)
}

func create(ctx context.Context, t *testing.T, svc *payment.Service, key string) payment.Payment {
	t.Helper()
	p, err := svc.Create(ctx, key, input)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func redispatch(ctx context.Context, t *testing.T, svc *work.Redispatcher, now time.Time, want int) {
	t.Helper()
	got, err := svc.RedispatchDue(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("%d pagamentos republicados, esperava %d", got, want)
	}
}

func TestCreatePublishesOnce(t *testing.T) {
	ctx, _, repo := newRepository(t)
	pub := &recorder{}
	svc := payment.NewService(repo, pub, quiet)
	p := create(ctx, t, svc, "k")
	create(ctx, t, svc, "k")
	if pub.count[p.ID] != 1 || len(pub.count) != 1 {
		t.Fatalf("publicações = %v, esperava uma de %s", pub.count, p.ID)
	}
}

func TestPaymentNotPublishedIsRecovered(t *testing.T) {
	ctx, _, repo := newRepository(t)
	pub := &recorder{down: true}
	svc := payment.NewService(repo, pub, quiet)
	p := create(ctx, t, svc, "k") // gravado, mas não publicado

	sweeper := work.NewRedispatcher(repo, pub)
	pub.down = false
	redispatch(ctx, t, sweeper, p.NextActionAt.Add(-time.Millisecond), 0)

	// Morre de novo, agora entre adiar o vencimento e publicar.
	pub.down = true
	if _, err := sweeper.RedispatchDue(ctx, p.NextActionAt); err == nil {
		t.Fatal("a falha da fila deveria aparecer")
	}
	pub.down = false
	redispatch(ctx, t, sweeper, p.NextActionAt, 0)
	redispatch(ctx, t, sweeper, p.NextActionAt.Add(time.Hour), 1)
	if pub.count[p.ID] != 1 {
		t.Fatalf("publicações = %v, esperava uma de %s", pub.count, p.ID)
	}
}

func TestSimultaneousSweepersPublishOnce(t *testing.T) {
	ctx, _, repo := newRepository(t)
	const payments, replicas = 20, 5
	down := payment.NewService(repo, &recorder{down: true}, quiet)
	for i := range payments {
		create(ctx, t, down, fmt.Sprint(i))
	}

	pub := &recorder{}
	later := time.Now().Add(time.Hour)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range replicas {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := work.NewRedispatcher(repo, pub).RedispatchDue(ctx, later); err != nil {
				t.Error(err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if len(pub.count) != payments {
		t.Fatalf("%d pagamentos publicados, esperava %d", len(pub.count), payments)
	}
	for id, n := range pub.count {
		if n != 1 {
			t.Errorf("%s publicado %d vezes, esperava 1", id, n)
		}
	}
}

// Na fila real, a republicação feita logo depois da primeira publicação não
// pode cair na janela de deduplicação da FIFO.
func TestRepublishedMessageReachesQueue(t *testing.T) {
	ctx, cfg, repo := newRepository(t)
	client := sqs.NewFromConfig(cfg)
	name, dlq := localstacktest.QueueNames(t, client)
	url, err := infra.EnsureQueues(ctx, client, name, dlq)
	if err != nil {
		t.Fatal(err)
	}
	svc := payment.NewService(repo, queue.NewPublisher(client, url), quiet)
	receive := func(want string) {
		t.Helper()
		out, err := client.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: &url, WaitTimeSeconds: 5,
			MessageSystemAttributeNames: []types.MessageSystemAttributeName{types.MessageSystemAttributeNameMessageGroupId}})
		if err != nil {
			t.Fatal(err)
		}
		if len(out.Messages) != 1 {
			t.Fatalf("%d mensagens, esperava 1", len(out.Messages))
		}
		var msg queue.WorkMessage
		if err := json.Unmarshal([]byte(aws.ToString(out.Messages[0].Body)), &msg); err != nil {
			t.Fatal(err)
		}
		if msg.PaymentID != want || out.Messages[0].Attributes["MessageGroupId"] != want {
			t.Fatalf("mensagem = %+v, atributos = %v, esperava %s", msg, out.Messages[0].Attributes, want)
		}
		if _, err := client.DeleteMessage(ctx, &sqs.DeleteMessageInput{QueueUrl: &url, ReceiptHandle: out.Messages[0].ReceiptHandle}); err != nil {
			t.Fatal(err)
		}
	}

	p := create(ctx, t, svc, "k")
	receive(p.ID)
	redispatch(ctx, t, work.NewRedispatcher(repo, queue.NewPublisher(client, url)), p.NextActionAt, 1)
	receive(p.ID)
}
