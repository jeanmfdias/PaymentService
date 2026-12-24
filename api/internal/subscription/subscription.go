// Package subscription contém o domínio de assinatura: estruturas e regras.
//
// A assinatura não fala com gateway. Ela abre um pagamento por tentativa, que
// segue o caminho de qualquer outro, e reage ao resultado dele.
package subscription

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"desafio/api/internal/payment"
)

type Status string

const (
	StatusActive  Status = "ACTIVE"
	StatusPastDue Status = "PAST_DUE"
)

// IDPrefix distingue assinaturas de pagamentos e estornos na fila e no índice.
const IDPrefix = "sub_"

const (
	day = 24 * time.Hour

	// maxRetries são as novas tentativas de um ciclo: 24, 48 e 72 horas depois da
	// primeira recusa.
	maxRetries = 3

	// checkDelay é quando conferir um pagamento aberto cujo aviso de conclusão não
	// chegou. O caminho normal é o aviso, logo depois do resultado.
	checkDelay = time.Minute

	// Atrasos menores que isto entre vencer e cobrar são só o tempo da fila e do
	// gateway, e não deslocam as novas tentativas.
	ignoredDelay = time.Minute
)

// endsOnDecline são as recusas em que não adianta tentar de novo. Qualquer outra
// falha, inclusive gateways fora do ar, segue o calendário de tentativas.
var endsOnDecline = map[string]bool{
	payment.DeclineStolenCard: true,
}

var (
	ErrNotFound = errors.New("assinatura não encontrada")
	ErrInvalid  = errors.New("pedido inválido")
	// ErrConflict indica que a assinatura, ou um pagamento dela, mudou desde a
	// leitura. Basta ler e decidir de novo.
	ErrConflict = errors.New("a assinatura mudou durante o processamento")
)

// Subscription guarda o CardToken para cobrar. Ele não pode aparecer em logs nem
// em respostas da API.
type Subscription struct {
	ID           string
	Status       Status
	Amount       int64 // centavos
	Currency     string
	CardToken    string
	CustomerRef  string
	IntervalDays int
	// NextChargeAt é o vencimento da próxima cobrança, seja um ciclo novo ou uma
	// nova tentativa. Zero em PAST_DUE.
	NextChargeAt time.Time

	Cycle           int       // ciclo atual, a partir de 1
	CycleDueAt      time.Time // vencimento original do ciclo: não muda com as tentativas
	FirstDeclinedAt time.Time // primeira recusa do ciclo
	Charging        bool      // o último pagamento do ciclo ainda não foi avaliado
	Charges         []Charge

	// RunUntil é a data até onde run-renewals mandou processar. Fica gravada porque
	// a cobrança termina no worker, depois da chamada, e o que mais tiver vencido
	// até ela ainda precisa ser cobrado.
	RunUntil time.Time
	// WakeAt é quando a assinatura volta para a fila, em tempo real. Zero significa
	// que não há nada a fazer.
	WakeAt    time.Time
	CreatedAt time.Time
	Version   int64 // muda a cada escrita
}

// Charge é uma tentativa de cobrar um ciclo.
type Charge struct {
	Cycle     int
	Try       int // começa em 1
	PaymentID string
	DueAt     time.Time
	OpenedAt  time.Time
}

// cycleCharges são as cobranças do ciclo atual.
func (s Subscription) cycleCharges() []Charge {
	i := slices.IndexFunc(s.Charges, func(c Charge) bool { return c.Cycle == s.Cycle })
	if i < 0 {
		return nil
	}
	return s.Charges[i:]
}

func (s Subscription) due(now time.Time) bool {
	return s.Status == StatusActive && !s.Charging && !s.NextChargeAt.After(now)
}

// open prepara a próxima cobrança do ciclo. O id do pagamento sai do ciclo e da
// tentativa: abrir a mesma duas vezes seria gravar o mesmo pagamento, e o banco
// recusa.
func (s *Subscription) open(now, clock time.Time) (Charge, payment.Payment) {
	try := len(s.cycleCharges()) + 1
	c := Charge{Cycle: s.Cycle, Try: try, PaymentID: paymentID(s.ID, s.Cycle, try), DueAt: s.NextChargeAt, OpenedAt: now}
	p := payment.New(c.PaymentID, payment.CreateInput{Amount: s.Amount, Currency: s.Currency, CardToken: s.CardToken, CustomerRef: s.CustomerRef}, clock)
	p.SubscriptionID = s.ID
	s.Charging, s.WakeAt = true, clock.Add(checkDelay)
	return c, p
}

// renew fecha o ciclo pago. O próximo conta do vencimento, e não da hora em que a
// cobrança rodou.
func (s *Subscription) renew(now, clock time.Time) {
	s.Status, s.Charging, s.FirstDeclinedAt = StatusActive, false, time.Time{}
	s.Cycle++
	s.CycleDueAt = s.CycleDueAt.Add(time.Duration(s.IntervalDays) * day)
	s.schedule(s.CycleDueAt, now, clock)
}

// decline reage à recusa de p, o pagamento da cobrança c.
func (s *Subscription) decline(c Charge, p payment.Payment, now, clock time.Time) {
	s.Charging = false
	if c.Try == 1 {
		s.FirstDeclinedAt = declinedAt(c, p)
	}
	if c.Try > maxRetries || slices.ContainsFunc(p.Attempts, func(a payment.Attempt) bool { return endsOnDecline[a.DeclineCode] }) {
		s.Status, s.NextChargeAt, s.WakeAt = StatusPastDue, time.Time{}, time.Time{}
		return
	}
	s.schedule(s.FirstDeclinedAt.Add(time.Duration(c.Try)*day), now, clock)
}

func (s *Subscription) schedule(next, now, clock time.Time) {
	s.NextChargeAt, s.WakeAt = next, next
	if !next.After(now) {
		s.WakeAt = clock // já venceu, talvez só na data pedida a run-renewals
	}
}

// declinedAt é a hora da recusa no calendário da assinatura, que run-renewals pode
// ter adiantado: a hora em que a cobrança abriu mais o tempo que ela levou.
func declinedAt(c Charge, p payment.Payment) time.Time {
	at := c.OpenedAt
	if at.Sub(c.DueAt) < ignoredDelay {
		at = c.DueAt
	}
	return at.Add(max(0, p.ConcludedAt.Sub(p.CreatedAt).Truncate(ignoredDelay)))
}

// paymentID separa com "-" porque o id do estorno usa "_" depois do id do
// pagamento.
func paymentID(subscriptionID string, cycle, try int) string {
	return fmt.Sprintf("%s%s-%d-%d", payment.IDPrefix, strings.TrimPrefix(subscriptionID, IDPrefix), cycle, try)
}
