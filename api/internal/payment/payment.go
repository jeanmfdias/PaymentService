// Package payment contém o domínio de pagamento: estruturas e regras.
package payment

import (
	"errors"
	"time"
)

type Status string

const (
	StatusProcessing        Status = "PROCESSING"
	StatusCaptured          Status = "CAPTURED"
	StatusDeclined          Status = "DECLINED"
	StatusUnknown           Status = "UNKNOWN"
	StatusPartiallyRefunded Status = "PARTIALLY_REFUNDED"
	StatusRefunded          Status = "REFUNDED"
)

var (
	ErrNotFound = errors.New("pagamento não encontrado")
	ErrInvalid  = errors.New("pedido inválido")
)

// Payment guarda o CardToken para o worker cobrar. Ele não pode aparecer em
// logs nem em respostas da API.
type Payment struct {
	ID             string
	Status         Status
	Amount         int64 // centavos
	Currency       string
	CardToken      string
	CustomerRef    string
	RefundedAmount int64
	Attempts       []Attempt
	CreatedAt      time.Time
	// NextActionAt é quando o pagamento passa a ser considerado parado e deve
	// voltar para a fila. Zero significa que não há nada pendente.
	NextActionAt time.Time
}

// Attempt é uma tentativa de cobrança em um gateway.
type Attempt struct {
	ID                string
	Gateway           string
	Status            string
	DeclineCode       string
	ProviderReference string
}
