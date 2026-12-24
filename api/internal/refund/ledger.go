package refund

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"desafio/api/internal/work"
)

const (
	// responseWindow é por quanto tempo depois do envio ainda pode chegar a
	// resposta do gateway: o timeout da chamada, de 5 s, e uma folga.
	responseWindow = 10 * time.Second

	// Quanto um aviso espera pela resposta do mesmo estorno. Precisa caber no
	// tempo que o gateway dá ao webhook, que é de 5 s.
	noticeWait = 2 * time.Second
	noticePoll = 100 * time.Millisecond
)

// LedgerRepository mantém esta conta sempre verdadeira, em uma transação por
// passo: saldo comprometido = total estornado + valor dos estornos pendentes.
type LedgerRepository interface {
	// ListPending devolve os estornos do pagamento que ainda não terminaram.
	ListPending(ctx context.Context, paymentID string) ([]Refund, error)
	// IsRecorded diz se o estorno do gateway já foi contado.
	IsRecorded(ctx context.Context, paymentID, reference string) (bool, error)
	// ListUnclaimed devolve os estornos do gateway já contados e sem dono: os que
	// não se sabe se são de um pedido nosso ou do painel.
	ListUnclaimed(ctx context.Context, paymentID string) ([]Confirmation, error)
	// Confirm conta o estorno do gateway no total e, se refundID não for vazio,
	// conclui esse estorno, cuja reserva vira valor estornado. Devolve
	// ErrAlreadyRecorded ou ErrNotPending, nessa ordem, sem gravar nada.
	Confirm(ctx context.Context, paymentID, refundID string, c Confirmation) error
	// Settle conclui um estorno com uma confirmação que já foi contada, e devolve a
	// reserva. Devolve ErrNotPending se ele já terminou, ou ErrClaimed se a
	// confirmação for de outro.
	Settle(ctx context.Context, refundID string, c Confirmation) error
	// Finish conclui um estorno cuja confirmação foi contada para outro, e devolve
	// a reserva. Devolve ErrNotPending se ele já terminou.
	Finish(ctx context.Context, refundID string, c Confirmation) error
	// Hasten muda o vencimento para next, se houver trabalho e ninguém com a posse.
	Hasten(ctx context.Context, id string, now, next time.Time) (bool, error)
}

// Ledger registra os estornos feitos pelos gateways, pedidos por nós ou não. Cada
// um conta uma vez no saldo, pelo id que o gateway lhe deu.
type Ledger struct {
	repo LedgerRepository
	log  *slog.Logger
	wait time.Duration
}

func NewLedger(repo LedgerRepository, log *slog.Logger) *Ledger {
	return &Ledger{repo: repo, log: log, wait: noticeWait}
}

// RecordNotice conta um estorno avisado por webhook. O aviso não diz se o estorno
// foi pedido por nós, nem qual dos nossos ele é. Por isso só soma no saldo, e
// nunca conclui um estorno: quem sabe de qual se trata é a resposta do gateway.
func (l *Ledger) RecordNotice(ctx context.Context, paymentID string, c Confirmation) error {
	pending, err := l.awaitResponse(ctx, paymentID, c)
	if err != nil {
		return err
	}
	err = l.repo.Confirm(ctx, paymentID, "", c)
	if errors.Is(err, ErrAlreadyRecorded) {
		return nil
	}
	if err != nil {
		return err
	}
	l.logRecorded(ctx, paymentID, "", c)
	for _, r := range pending {
		// Se a resposta deste se perdeu, o aviso pode ser a que faltava.
		if _, err := l.repo.Hasten(ctx, r.ID, c.At, c.At); err != nil {
			l.log.WarnContext(ctx, "estorno não antecipado", "refundId", r.ID, "error", err)
		}
	}
	return nil
}

// awaitResponse dá um instante para a resposta chegar, se houver um estorno igual
// em andamento. O aviso costuma chegar junto com ela. Sem a espera, o valor
// ficaria comprometido em dobro por esse instante, o que é seguro mas recusaria
// pedidos válidos. Devolve os estornos que o aviso pode confirmar.
func (l *Ledger) awaitResponse(ctx context.Context, paymentID string, c Confirmation) ([]Refund, error) {
	for deadline := time.Now().Add(l.wait); ; {
		pending, err := l.repo.ListPending(ctx, paymentID)
		if err != nil {
			return nil, err
		}
		pending = slices.DeleteFunc(pending, func(r Refund) bool { return r.SentAt.IsZero() || r.Amount != c.Amount })
		inFlight := slices.ContainsFunc(pending, func(r Refund) bool { return c.At.Sub(r.SentAt) < responseWindow })
		if !inFlight || time.Now().After(deadline) {
			return pending, nil
		}
		if recorded, err := l.repo.IsRecorded(ctx, paymentID, c.Reference); err != nil || recorded {
			return pending, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(noticePoll):
		}
	}
}

// RecordResponse conclui r com o estorno que o gateway confirmou ao responder.
func (l *Ledger) RecordResponse(ctx context.Context, r Refund, c Confirmation) error {
	err := l.repo.Confirm(ctx, r.PaymentID, r.ID, c)
	switch {
	case errors.Is(err, ErrAlreadyRecorded):
		err := l.claim(ctx, r, c) // o aviso chegou antes
		if !errors.Is(err, ErrClaimed) {
			return err
		}
		// A resposta é a prova de que o estorno é deste. O outro foi dado como feito
		// por engano, e só uma pessoa pode dizer se ele saiu.
		l.log.ErrorContext(ctx, "estorno do gateway atribuído a dois pedidos: confira no painel",
			"paymentId", r.PaymentID, "refundId", r.ID, "providerReference", c.Reference, "amount", c.Amount)
		if err := l.repo.Finish(ctx, r.ID, c); !errors.Is(err, ErrNotPending) {
			return err
		}
		return nil
	case errors.Is(err, ErrNotPending):
		// Este já tinha sido concluído por um aviso, que então era de outro estorno.
		// O dinheiro deste também saiu, e precisa ser contado.
		err = l.repo.Confirm(ctx, r.PaymentID, "", c)
		if errors.Is(err, ErrAlreadyRecorded) {
			return nil
		}
	}
	if err == nil {
		l.logRecorded(ctx, r.PaymentID, r.ID, c)
	}
	return err
}

// FindLostResponse procura um aviso para um estorno cuja resposta se perdeu, em um
// gateway que não aceita reenvio. Só vale um aviso sem dono, do mesmo valor e que
// possa ser dele. Diz se r foi concluído.
func (l *Ledger) FindLostResponse(ctx context.Context, r Refund, now time.Time) (bool, error) {
	// A ordem importa. Quem já tem aviso foi enviado antes dele, então aparece como
	// pendente na segunda leitura, ou já concluiu e ficou com o aviso.
	unclaimed, err := l.repo.ListUnclaimed(ctx, r.PaymentID)
	if err != nil {
		return false, err
	}
	pending, err := l.repo.ListPending(ctx, r.PaymentID)
	if err != nil {
		return false, err
	}
	others := slices.DeleteFunc(pending, func(o Refund) bool { return o.ID == r.ID || o.Amount != r.Amount || o.SentAt.IsZero() })
	c, ok := chooseNotice(r, others, unclaimed, now)
	if !ok {
		return false, nil
	}
	err = l.claim(ctx, r, c)
	if errors.Is(err, ErrClaimed) {
		return false, nil
	}
	return err == nil, err
}

// chooseNotice escolhe, entre os avisos que podem ser de r, o que serve a menos
// estornos iguais. Pegar outro poderia deixar um deles só com avisos que não pode
// usar, parado para sempre. Se um estorno ainda em andamento puder ser o dono, o
// aviso fica de fora: a resposta dele ainda pode chegar.
func chooseNotice(r Refund, others []Refund, unclaimed []Confirmation, now time.Time) (Confirmation, bool) {
	var best Confirmation
	fewest := len(others) + 1
	for _, c := range unclaimed {
		if c.Amount != r.Amount || !r.mayOwn(c) {
			continue
		}
		rivals, inFlight := 0, false
		for _, o := range others {
			if o.mayOwn(c) {
				rivals++
				inFlight = inFlight || now.Sub(o.SentAt) < work.LeaseDuration
			}
		}
		if !inFlight && rivals < fewest {
			best, fewest = c, rivals
		}
	}
	return best, fewest <= len(others)
}

// mayOwn diz se o aviso pode ser deste estorno: só se não existia antes do envio. A
// hora não serve para isso, porque a do aviso vem do relógio da API, e a do envio,
// do relógio do worker. Ela só é usada se o envio não gravou a lista.
func (r Refund) mayOwn(c Confirmation) bool {
	if r.KnownNotices == nil {
		return !c.At.Before(r.SentAt)
	}
	return !slices.Contains(r.KnownNotices, c.Reference)
}

func (l *Ledger) unclaimedReferences(ctx context.Context, paymentID string) ([]string, error) {
	unclaimed, err := l.repo.ListUnclaimed(ctx, paymentID)
	if err != nil {
		return nil, err
	}
	var references []string
	for _, c := range unclaimed {
		references = append(references, c.Reference)
	}
	return references, nil
}

func (l *Ledger) claim(ctx context.Context, r Refund, c Confirmation) error {
	err := l.repo.Settle(ctx, r.ID, c)
	if errors.Is(err, ErrNotPending) {
		return nil
	}
	if err == nil {
		l.log.InfoContext(ctx, "estorno concluído com o aviso já contado", "paymentId", r.PaymentID, "refundId", r.ID, "providerReference", c.Reference)
	}
	return err
}

func (l *Ledger) logRecorded(ctx context.Context, paymentID, refundID string, c Confirmation) {
	l.log.InfoContext(ctx, "estorno contado no saldo", "paymentId", paymentID, "refundId", refundID,
		"providerReference", c.Reference, "amount", c.Amount)
}
