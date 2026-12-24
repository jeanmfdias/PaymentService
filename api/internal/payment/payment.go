// Package payment contém o domínio de pagamento: estruturas e regras.
package payment

import (
	"errors"
	"slices"
	"time"

	"desafio/api/internal/work"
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
	// ConcludedAt é quando o worker chegou ao resultado final. Zero se quem
	// concluiu foi um webhook.
	ConcludedAt time.Time
	// SubscriptionID é a assinatura que abriu o pagamento, se houver.
	SubscriptionID string
}

// New monta um pagamento a cobrar. O pedido já deve ter sido validado.
func New(id string, in CreateInput, now time.Time) Payment {
	return Payment{ID: id, Status: StatusProcessing, Amount: in.Amount, Currency: in.Currency, CardToken: in.CardToken,
		CustomerRef: in.CustomerRef, CreatedAt: now, NextActionAt: now.Add(work.DispatchGrace)}
}

type AttemptStatus string

const (
	AttemptSending  AttemptStatus = "SENDING" // gravada antes de chamar o gateway
	AttemptPending  AttemptStatus = "PENDING"
	AttemptUnknown  AttemptStatus = "UNKNOWN"
	AttemptCaptured AttemptStatus = "CAPTURED"
	AttemptDeclined AttemptStatus = "DECLINED"
	AttemptFailed   AttemptStatus = "FAILED" // o gateway não processou
)

// Captured devolve a tentativa que cobrou o cliente, se houver.
func (p Payment) Captured() (Attempt, bool) {
	i := slices.IndexFunc(p.Attempts, func(a Attempt) bool { return a.Status == AttemptCaptured })
	if i < 0 {
		return Attempt{}, false
	}
	return p.Attempts[i], true
}

// StatusAfterRefunds dá o status de um pagamento a partir do gravado e do total
// estornado. Calcular na leitura impede que os dois se contradigam.
func StatusAfterRefunds(stored Status, amount, refunded int64) Status {
	switch {
	case stored != StatusCaptured || refunded <= 0:
		return stored
	case refunded >= amount:
		return StatusRefunded
	}
	return StatusPartiallyRefunded
}

// Attempt é uma tentativa de cobrança em um gateway.
type Attempt struct {
	ID                string
	Number            int // começa em 1
	Gateway           string
	Status            AttemptStatus
	DeclineCode       string
	ProviderReference string
	CreatedAt         time.Time
	SentAt            time.Time // último envio ao gateway
	Accepted          bool      // há indício de que o gateway cobrou
}
