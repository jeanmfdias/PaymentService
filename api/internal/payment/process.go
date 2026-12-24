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
	// ProcessTimeout limita um processamento: uma consulta e uma cobrança
	// por gateway, de até 5 s cada, mais as escritas. A ordem importa:
	// ProcessTimeout < leaseDuration < visibility timeout da fila (60 s).
	ProcessTimeout = 30 * time.Second
	leaseDuration  = 40 * time.Second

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
// gravada antes de cada chamada e da consulta antes de qualquer reenvio.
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
	// StartAttempt grava a nova tentativa e, na mesma escrita, o resultado da
	// anterior, se houver.
	StartAttempt(ctx context.Context, lease Lease, previous *Attempt, a Attempt) error
	// RecordResend grava a.SentAt antes de um reenvio.
	RecordResend(ctx context.Context, lease Lease, a Attempt) error
	// SaveOutcome grava juntos o pagamento e a tentativa, e encerra a posse.
	SaveOutcome(ctx context.Context, lease Lease, p Payment, a Attempt) error
}

// Processor cobra os pagamentos que chegam pela fila.
type Processor struct {
	repo    ProcessRepository
	cascade Cascade
	log     *slog.Logger
	now     func() time.Time
}

func NewProcessor(repo ProcessRepository, cascade Cascade, log *slog.Logger) *Processor {
	return &Processor{repo: repo, cascade: cascade, log: log, now: time.Now}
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
	attempt, result, err := s.advance(ctx, lease, p)
	if err != nil {
		return err
	}
	return s.conclude(ctx, lease, p, attempt, result)
}

// advance descobre o resultado da tentativa em aberto, ou abre a primeira, e
// segue a cascata enquanto o resultado permitir outro gateway.
func (s *Processor) advance(ctx context.Context, lease Lease, p Payment) (Attempt, ChargeResult, error) {
	var (
		current Attempt
		result  ChargeResult
		err     error
	)
	if len(p.Attempts) == 0 {
		if len(s.cascade) == 0 {
			return Attempt{}, ChargeResult{}, errors.New("nenhum gateway configurado")
		}
		current, result, err = s.open(ctx, lease, p, s.cascade[0], nil)
	} else {
		current, result, err = s.resolve(ctx, lease, p, p.Attempts[len(p.Attempts)-1])
	}
	attempts := p.Attempts
	for err == nil && allowsNext(result) {
		attempts = append(attempts, current)
		g, ok := s.cascade.next(attempts)
		if !ok {
			break
		}
		finished := current.with(result)
		current, result, err = s.open(ctx, lease, p, g, &finished)
	}
	return current, result, err
}

// open grava a tentativa e cobra. Gravar antes da chamada é o que avisa o próximo
// worker de que pode haver uma cobrança, se este morrer daqui em diante.
func (s *Processor) open(ctx context.Context, lease Lease, p Payment, g Gateway, previous *Attempt) (Attempt, ChargeResult, error) {
	number := 1
	if previous != nil {
		number = previous.Number + 1
	}
	a := newAttempt(p.ID, number, g.Name(), s.clock())
	if err := s.repo.StartAttempt(ctx, lease, previous, a); err != nil {
		return Attempt{}, ChargeResult{}, err
	}
	result, err := s.send(ctx, lease, p, g, a)
	return a, result, err
}

// resolve descobre a verdade sobre uma tentativa sem resultado conhecido.
func (s *Processor) resolve(ctx context.Context, lease Lease, p Payment, a Attempt) (Attempt, ChargeResult, error) {
	g, ok := s.cascade.byName(a.Gateway)
	if !ok {
		return Attempt{}, ChargeResult{}, fmt.Errorf("gateway %q da tentativa %s não está configurado", a.Gateway, a.ID)
	}
	result := g.Lookup(ctx, a.ID)
	s.logResult(ctx, "cobrança consultada", p.ID, a, result)
	if result.Outcome != OutcomeNotFound {
		return a, result, nil
	}

	settled := s.clock().Sub(a.SentAt) >= settleTime
	if !g.Idempotent() && (a.Accepted || !settled) {
		// Reenviar poderia cobrar de novo: o envio anterior ainda pode chegar, ou
		// já houve indício de cobrança. Resta consultar outra vez.
		return a, ChargeResult{Outcome: OutcomeUnknown}, nil
	}
	a.SentAt = s.clock()
	if err := s.repo.RecordResend(ctx, lease, a); err != nil {
		return Attempt{}, ChargeResult{}, err
	}
	result, err := s.send(ctx, lease, p, g, a)
	if result.Outcome == OutcomeNotProcessed && (a.Accepted || !settled) {
		// A garantia vale só para este envio, e não para o anterior.
		result.Outcome = OutcomeUnknown
	}
	return a, result, err
}

func (s *Processor) send(ctx context.Context, lease Lease, p Payment, g Gateway, a Attempt) (ChargeResult, error) {
	// Um worker que ficou congelado não pode cobrar depois de perder a posse: o
	// próximo conta com isso para decidir quando reenviar.
	if ctx.Err() != nil || !s.clock().Before(lease.Until) {
		return ChargeResult{}, fmt.Errorf("cobrança %s não enviada: %w", a.ID, ErrLeaseLost)
	}
	result := g.Charge(ctx, ChargeRequest{AttemptID: a.ID, Amount: p.Amount, Currency: p.Currency, CardToken: p.CardToken})
	s.logResult(ctx, "cobrança enviada", p.ID, a, result)
	return result, nil
}

// conclude traduz o resultado em estado e grava.
func (s *Processor) conclude(ctx context.Context, lease Lease, p Payment, a Attempt, result ChargeResult) error {
	p.Status, p.NextActionAt = StatusUnknown, time.Time{}
	switch result.Outcome {
	case OutcomeApproved:
		p.Status = StatusCaptured
	case OutcomeDeclined, OutcomeNotProcessed: // e não há outro gateway a tentar
		p.Status = StatusDeclined
	case OutcomePending:
		p.Status, p.NextActionAt = StatusProcessing, s.recheckAt(a)
	default:
		p.NextActionAt = s.recheckAt(a)
	}
	a = a.with(result)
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

// with aplica à tentativa o que se descobriu sobre ela.
func (a Attempt) with(r ChargeResult) Attempt {
	switch r.Outcome {
	case OutcomeApproved:
		a.Status = AttemptCaptured
	case OutcomeDeclined:
		a.Status = AttemptDeclined
	case OutcomeNotProcessed:
		a.Status = AttemptFailed
	case OutcomePending:
		a.Status = AttemptPending
	default:
		a.Status = AttemptUnknown
	}
	a.DeclineCode = r.DeclineCode
	if r.Reference != "" {
		a.ProviderReference = r.Reference
	}
	a.Accepted = a.Accepted || r.Accepted || r.Reference != ""
	return a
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
