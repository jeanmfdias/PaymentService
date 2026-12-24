package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"desafio/api/internal/idempotency"
	"desafio/api/internal/payment"
	"desafio/api/internal/refund"
	"desafio/api/internal/work"
)

// fakeDB responde como o DynamoDB em situações que o LocalStack não reproduz.
func fakeDB(t *testing.T, answer func(operation string, body []byte) (int, string)) *dynamodb.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_, operation, _ := strings.Cut(r.Header.Get("X-Amz-Target"), ".")
		status, reply := answer(operation, body)
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")
		w.WriteHeader(status)
		fmt.Fprint(w, reply)
	}))
	t.Cleanup(srv.Close)
	return dynamodb.New(dynamodb.Options{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL),
		Credentials: credentials.NewStaticCredentialsProvider("a", "b", "")})
}

// O LocalStack nunca devolve leitura atrasada, então o teste confere o pedido.
func TestBalanceDecisionsUseStrongReads(t *testing.T) {
	ctx, reads := context.Background(), 0
	db := fakeDB(t, func(operation string, body []byte) (int, string) {
		var in struct{ ConsistentRead bool }
		if err := json.Unmarshal(body, &in); err != nil || !in.ConsistentRead {
			t.Errorf("%s sem leitura forte: %s", operation, body)
		}
		reads++
		return 200, `{"Items":[],"Count":0}`
	})
	refunds, payments := NewRefunds(db, "t"), NewPayments(db, "t")
	_, _ = payments.Get(ctx, "pay_1")
	_, _ = refunds.Get(ctx, "ref_1_2")
	_, _ = refunds.ListPending(ctx, "pay_1")
	_, _ = refunds.ListUnclaimed(ctx, "pay_1")
	_, _ = refunds.IsRecorded(ctx, "pay_1", "re_1")
	if reads != 5 {
		t.Fatalf("%d leituras, esperava 5", reads)
	}
}

// Dois pedidos iguais ao mesmo tempo: a chave ainda está em conflito, e o saldo já
// foi consumido pelo primeiro. Recusar por saldo seria recusar um pedido aceito.
func TestKeyConflictIsNotReportedAsMissingBalance(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	tries := 0
	db := fakeDB(t, func(operation string, _ []byte) (int, string) {
		if operation == "GetItem" {
			return 200, fmt.Sprintf(`{"Item":{"ResourceID":{"S":"ref_1_original"},"CreatedAt":{"S":%q}}}`, formatTime(now))
		}
		first := "TransactionConflict"
		if tries++; tries > 1 {
			first = "ConditionalCheckFailed"
		}
		return 400, fmt.Sprintf(`{"__type":"com.amazonaws.dynamodb.v20120810#TransactionCanceledException","CancellationReasons":[{"Code":%q},{"Code":"ConditionalCheckFailed"},{"Code":"None"}]}`, first)
	})
	rec, err := NewRefunds(db, "t").Create(context.Background(), refund.Refund{ID: "ref_1_novo", PaymentID: "pay_1", Amount: 1, CreatedAt: now, NextActionAt: now},
		idempotency.Record{Scope: "refund", Key: "k", CreatedAt: now}, 1)
	if err != nil || rec.ResourceID != "ref_1_original" {
		t.Fatalf("registro = %+v, erro = %v, esperava o estorno original", rec, err)
	}
}

// Quem perdeu a posse não abre tentativa: ela autoriza uma cobrança.
func TestStartAttemptNeedsLease(t *testing.T) {
	ctx, repo := setup(t)
	p, err := payment.NewService(repo, nopPublisher{}, quiet).Create(ctx, "k", input)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old := work.NewLease(p.ID, now)
	for _, step := range []struct {
		lease work.Lease
		now   time.Time
	}{{old, now}, {work.NewLease(p.ID, now.Add(time.Minute)), now.Add(time.Minute)}} {
		if ok, err := repo.Claim(ctx, step.lease, step.now); err != nil || !ok {
			t.Fatalf("posse = %v, %v", ok, err)
		}
	}
	a := payment.Attempt{ID: "att_1", Number: 1, Gateway: "atlas", Status: payment.AttemptSending, CreatedAt: now, SentAt: now}
	if err := repo.StartAttempt(ctx, old, nil, a); !errors.Is(err, work.ErrLeaseLost) {
		t.Fatalf("erro = %v, esperava ErrLeaseLost", err)
	}
	if got, err := repo.Get(ctx, p.ID); err != nil || len(got.Attempts) != 0 {
		t.Fatalf("tentativas = %+v, %v", got.Attempts, err)
	}
}
