package refund

import "context"

// Outcome é o que se sabe de um estorno depois de falar com o gateway.
type Outcome string

const (
	OutcomeSucceeded    Outcome = "SUCCEEDED"
	OutcomeRefused      Outcome = "REFUSED"       // não estornou, e repetir não adianta
	OutcomeNotProcessed Outcome = "NOT_PROCESSED" // não estornou, mas vale repetir
	OutcomeUnknown      Outcome = "UNKNOWN"       // pode ter estornado
)

type Request struct {
	RefundID        string
	ChargeReference string
	Amount          int64 // centavos
}

type Result struct {
	Outcome   Outcome
	Reference string
	// Err explica o que não é sucesso. Só para log.
	Err error
}

// Gateway estorna cobranças. Na dúvida o resultado é OutcomeUnknown.
type Gateway interface {
	Name() string
	// Idempotent diz se Refund pode ser repetido com o mesmo RefundID sem
	// estornar de novo.
	Idempotent() bool
	Refund(ctx context.Context, req Request) Result
}
