package payment

import "context"

// Outcome é o que se sabe de uma cobrança depois de falar com o gateway.
type Outcome string

const (
	OutcomeApproved     Outcome = "APPROVED"
	OutcomeDeclined     Outcome = "DECLINED"
	OutcomePending      Outcome = "PENDING"       // aceita, ainda sem resultado
	OutcomeNotProcessed Outcome = "NOT_PROCESSED" // o gateway garante que não cobrou
	OutcomeNotFound     Outcome = "NOT_FOUND"     // só em Lookup: não há cobrança com esse id
	OutcomeUnknown      Outcome = "UNKNOWN"       // pode ter cobrado
)

type ChargeRequest struct {
	AttemptID string
	Amount    int64 // centavos
	Currency  string
	CardToken string
}

type ChargeResult struct {
	Outcome     Outcome
	DeclineCode string
	Reference   string
	// Err explica os resultados que não são resposta do banco. Só para log.
	Err error
}

// Gateway cobra cartões. Na dúvida o resultado é OutcomeUnknown, nunca
// OutcomeNotProcessed: este último autoriza uma nova cobrança.
type Gateway interface {
	Name() string
	// Charge pode ser repetido com o mesmo AttemptID sem cobrar de novo.
	Charge(ctx context.Context, req ChargeRequest) ChargeResult
	Lookup(ctx context.Context, attemptID string) ChargeResult
}
