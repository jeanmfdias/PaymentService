package repository

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

const maxTransactionTries = 10

// transact repete a transação enquanto outra estiver gravando os mesmos itens.
// O SDK não repete esse erro sozinho.
func (r *Payments) transact(ctx context.Context, in *dynamodb.TransactWriteItemsInput) error {
	for try := 1; ; try++ {
		_, err := r.db.TransactWriteItems(ctx, in)
		if err == nil || !onlyConflict(err) || try == maxTransactionTries {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(try)*10*time.Millisecond + rand.N(20*time.Millisecond)):
		}
	}
}

// onlyConflict é falso se alguma condição falhou: repetir não mudaria nada.
func onlyConflict(err error) bool {
	var cancelled *types.TransactionCanceledException
	if !errors.As(err, &cancelled) {
		return false
	}
	conflict := false
	for _, reason := range cancelled.CancellationReasons {
		switch aws.ToString(reason.Code) {
		case "", "None":
		case "TransactionConflict":
			conflict = true
		default:
			return false
		}
	}
	return conflict
}

// cancelledBy diz se a transação foi cancelada por code no item de índice i.
func cancelledBy(err error, i int, code string) bool {
	var cancelled *types.TransactionCanceledException
	return errors.As(err, &cancelled) && i < len(cancelled.CancellationReasons) &&
		aws.ToString(cancelled.CancellationReasons[i].Code) == code
}
