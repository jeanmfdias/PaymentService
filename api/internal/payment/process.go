package payment

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

const (
	// ProcessTimeout limita um processamento: uma consulta e uma cobrança, de
	// até 5 s cada, mais as escritas. A ordem importa:
	// ProcessTimeout < leaseDuration < visibility timeout da fila (60 s).
	ProcessTimeout = 20 * time.Second
	leaseDuration  = 30 * time.Second

	minRecheckDelay = 10 * time.Second
	maxRecheckDelay = 10 * time.Minute

	// settleTime é quanto um envio sem resposta ainda pode virar cobrança no
	// gateway. É uma suposição folgada: nossas chamadas desistem em 5 s.
	settleTime = 2 * time.Minute
)

// ErrLeaseLost indica que outro worker assumiu o pagamento.
var ErrLeaseLost = errors.New("outro worker assumiu o pagamento")

// Lease é a posse temporária de um pagamento por um worker. Ela evita trabalho
// repetido, mas não é o que impede a cobrança dupla: isso vem da tentativa
// gravada antes da chamada e do AttemptID fixo.
type Lease struct {
	PaymentID string
	Token     string
	Until     time.Time
}

// ProcessRepository é o que o processamento exige da persistência. As escritas
// devolvem ErrLeaseLost se a posse não for mais de lease.
type ProcessRepository interface {
	// Claim toma posse se o pagamento estiver pendente e sem dono em now, e
	// adia o vencimento para o fim da posse.
	Claim(ctx context.Context, lease Lease, now time.Time) (bool, error)
	Get(ctx context.Context, id string) (Payment, error)
	StartAttempt(ctx context.Context, lease Lease, a Attempt) error
	// RecordResend grava a.SentAt antes de um reenvio.
	RecordResend(ctx context.Context, lease Lease, a Attempt) error
	// SaveOutcome grava juntos o pagamento e a tentativa, e encerra a posse.
	SaveOutcome(ctx context.Context, lease Lease, p Payment, a Attempt) error
}

// Processor cobra os pagamentos que chegam pela fila.
type Processor struct {
	repo    ProcessRepository
	gateway Gateway
	log     *slog.Logger
	now     func() time.Time
}

func NewProcessor(repo ProcessRepository, gateway Gateway, log *slog.Logger) *Processor {
	return &Processor{repo: repo, gateway: gateway, log: log, now: time.Now}
}

// Process avança um pagamento. Pode ser chamado várias vezes, e ao mesmo tempo,
// para o mesmo id. Sem erro, a mensagem pode ser apagada: se ainda houver algo
// a fazer, o vencimento gravado traz o pagamento de volta.
func (s *Processor) Process(ctx context.Context, id string) error {
	now := s.clock()
	lease := Lease{PaymentID: id, Token: rand.Text(), Until: now.Add(leaseDuration)}
	claimed, err := s.repo.Claim(ctx, lease, now)
	if err != nil {
		return err
	}
	if !claimed {
		s.log.InfoContext(ctx, "mensagem ignorada: pagamento concluído ou com outro worker", "paymentId", id)
		return nil
	}
	p, err := s.repo.Get(ctx, id)
	if err != nil {
		return err
	}
	attempt, result, err := s.charge(ctx, lease, p)
	if err != nil {
		return err
	}
	return s.conclude(ctx, lease, p, attempt, result)
}

func (s *Processor) charge(ctx context.Context, lease Lease, p Payment) (Attempt, ChargeResult, error) {
	if len(p.Attempts) == 0 {
		a := newAttempt(p.ID, 1, s.gateway.Name(), s.clock())
		// Gravada antes da chamada: se o processo morrer depois daqui, o próximo
		// worker sabe que pode haver uma cobrança.
		if err := s.repo.StartAttempt(ctx, lease, a); err != nil {
			return Attempt{}, ChargeResult{}, err
		}
		return a, s.send(ctx, p, a), nil
	}

	// Já houve uma chamada sem resultado conhecido: primeiro descobre a verdade.
	a := p.Attempts[len(p.Attempts)-1]
	result := s.gateway.Lookup(ctx, a.ID)
	s.logResult(ctx, "cobrança consultada", p.ID, a, result)
	if result.Outcome == OutcomeNotFound {
		return s.resend(ctx, lease, p, a)
	}
	return a, result, nil
}

// resend repete uma cobrança que o gateway ainda não conhece. O envio anterior
// pode estar a caminho, mas o id é o mesmo e o gateway cobra cada id uma vez.
func (s *Processor) resend(ctx context.Context, lease Lease, p Payment, a Attempt) (Attempt, ChargeResult, error) {
	previous := a.SentAt
	a.SentAt = s.clock()
	if err := s.repo.RecordResend(ctx, lease, a); err != nil {
		return Attempt{}, ChargeResult{}, err
	}
	result := s.send(ctx, p, a)
	// A garantia vale só para este envio. O anterior ainda pode cobrar, e com
	// uma referência do gateway a cobrança já foi aceita.
	accepted := a.ProviderReference != ""
	if result.Outcome == OutcomeNotProcessed && (accepted || a.SentAt.Sub(previous) < settleTime) {
		result.Outcome = OutcomeUnknown
	}
	return a, result, nil
}

func (s *Processor) send(ctx context.Context, p Payment, a Attempt) ChargeResult {
	result := s.gateway.Charge(ctx, ChargeRequest{AttemptID: a.ID, Amount: p.Amount, Currency: p.Currency, CardToken: p.CardToken})
	s.logResult(ctx, "cobrança enviada", p.ID, a, result)
	return result
}

// conclude traduz o resultado em estado e grava.
func (s *Processor) conclude(ctx context.Context, lease Lease, p Payment, a Attempt, result ChargeResult) error {
	recheckAt := s.recheckAt(a)
	p.NextActionAt = time.Time{}
	switch result.Outcome {
	case OutcomeApproved:
		p.Status, a.Status = StatusCaptured, AttemptCaptured
	case OutcomeDeclined:
		p.Status, a.Status = StatusDeclined, AttemptDeclined
	case OutcomeNotProcessed:
		// Não houve cobrança e não há outro gateway para tentar.
		p.Status, a.Status = StatusDeclined, AttemptFailed
	case OutcomePending:
		p.Status, a.Status, p.NextActionAt = StatusProcessing, AttemptPending, recheckAt
	default:
		p.Status, a.Status, p.NextActionAt = StatusUnknown, AttemptUnknown, recheckAt
	}
	a.DeclineCode = result.DeclineCode
	if result.Reference != "" {
		a.ProviderReference = result.Reference
	}
	if err := s.repo.SaveOutcome(ctx, lease, p, a); err != nil {
		return err
	}
	s.log.InfoContext(ctx, "pagamento atualizado", "paymentId", p.ID, "status", p.Status)
	return nil
}

// recheckAt espera o mesmo tempo que a tentativa já tem de vida, dentro dos
// limites. O efeito é dobrar o intervalo a cada consulta, sem um contador.
func (s *Processor) recheckAt(a Attempt) time.Time {
	now := s.clock()
	return now.Add(min(max(now.Sub(a.CreatedAt), minRecheckDelay), maxRecheckDelay))
}

func (s *Processor) logResult(ctx context.Context, msg, paymentID string, a Attempt, r ChargeResult) {
	attrs := []any{"paymentId", paymentID, "attemptId", a.ID, "gateway", a.Gateway, "outcome", r.Outcome,
		"declineCode", r.DeclineCode, "providerReference", r.Reference}
	if r.Err != nil {
		s.log.WarnContext(ctx, msg, append(attrs, "error", r.Err)...)
		return
	}
	s.log.InfoContext(ctx, msg, attrs...)
}

func (s *Processor) clock() time.Time { return s.now().UTC().Truncate(time.Millisecond) }

// newAttempt deriva o id do pagamento e do número: a mesma tentativa tem sempre
// o mesmo id, e a partir dele se chega ao pagamento.
func newAttempt(paymentID string, number int, gateway string, now time.Time) Attempt {
	return Attempt{
		ID:     fmt.Sprintf("att_%s_%d", strings.TrimPrefix(paymentID, idPrefix), number),
		Number: number, Gateway: gateway, Status: AttemptSending, CreatedAt: now, SentAt: now,
	}
}
