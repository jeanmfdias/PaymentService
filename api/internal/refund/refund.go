// Package refund contém o domínio de estorno: estruturas e regras.
package refund

import (
	"crypto/rand"
	"errors"
	"strings"
	"time"
)

type Status string

const (
	StatusProcessing Status = "PROCESSING"
	StatusSucceeded  Status = "SUCCEEDED"
	StatusFailed     Status = "FAILED"
)

var (
	ErrNotFound            = errors.New("estorno não encontrado")
	ErrInvalid             = errors.New("pedido de estorno inválido")
	ErrNotRefundable       = errors.New("o pagamento não foi capturado, então não há o que estornar")
	ErrInsufficientBalance = errors.New("o valor passa do saldo disponível para estorno")

	// ErrAlreadyRecorded: este estorno do gateway já foi contado no saldo.
	ErrAlreadyRecorded = errors.New("estorno do gateway já contado")
	// ErrNotPending: o estorno já terminou.
	ErrNotPending = errors.New("estorno já concluído")
	// ErrClaimed: este estorno do gateway já foi atribuído a outro pedido nosso.
	ErrClaimed = errors.New("estorno do gateway já atribuído a outro pedido")
)

// Refund é um estorno pedido pela API. Enquanto não termina, o valor fica
// reservado no pagamento.
type Refund struct {
	ID        string
	PaymentID string
	Amount    int64 // centavos
	Status    Status
	// Gateway e ChargeReference dizem qual cobrança estornar.
	Gateway           string
	ChargeReference   string
	ProviderReference string // id do estorno no gateway
	CreatedAt         time.Time
	// SentAt é o último envio que pode ter tido efeito. Zero significa que é
	// certo que o gateway não estornou.
	SentAt time.Time
	// KnownNotices são os avisos sem dono que já existiam antes do envio, e por
	// isso não podem ser dele. Só usado se o gateway não aceita reenvio. Nil
	// significa que o envio é de uma versão que não gravava a lista.
	KnownNotices []string
	NextActionAt time.Time
}

// Confirmation é um estorno que o gateway diz ter feito.
type Confirmation struct {
	Reference string // id do estorno no gateway: cada um conta uma vez no saldo
	Amount    int64
	At        time.Time
}

const (
	// IDPrefix distingue estornos de pagamentos na fila e no índice.
	IDPrefix = "ref_"

	paymentIDPrefix = "pay_"
	maxIDLength     = 255
)

// newID inclui o id do pagamento, para que o estorno seja lido direto pela
// chave, sem índice.
func newID(paymentID string) string {
	return IDPrefix + strings.TrimPrefix(paymentID, paymentIDPrefix) + "_" + rand.Text()
}

// PaymentIDOf desfaz newID.
func PaymentIDOf(id string) (string, bool) {
	rest, ok := strings.CutPrefix(id, IDPrefix)
	payment, suffix, separated := strings.Cut(rest, "_")
	if !ok || !separated || payment == "" || suffix == "" || len(id) > maxIDLength {
		return "", false
	}
	return paymentIDPrefix + payment, true
}
