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
		return l.claim(ctx, r, c) // o aviso chegou antes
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
// gateway que não aceita reenvio. Só vale um aviso sem dono, do mesmo valor e
// posterior ao envio. Se outro estorno igual ainda puder receber a resposta, o
// aviso pode ser dele: é preciso esperar. Diz se r foi concluído.
func (l *Ledger) FindLostResponse(ctx context.Context, r Refund, now time.Time) (bool, error) {
	// A ordem importa. Quem já tem aviso foi enviado antes dele, então aparece como
	// pendente na segunda leitura, ou já concluiu e ficou com o aviso.
	unclaimed, err := l.repo.ListUnclaimed(ctx, r.PaymentID)
	if err != nil {
		return false, err
	}
	i := slices.IndexFunc(unclaimed, func(c Confirmation) bool { return c.Amount == r.Amount && !c.At.Before(r.SentAt) })
	if i < 0 {
		return false, nil
	}
	pending, err := l.repo.ListPending(ctx, r.PaymentID)
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(pending, func(other Refund) bool {
		return other.ID != r.ID && other.Amount == r.Amount && !other.SentAt.IsZero() && now.Sub(other.SentAt) < work.LeaseDuration
	}) {
		return false, nil
	}
	err = l.claim(ctx, r, unclaimed[i])
	if errors.Is(err, ErrClaimed) {
		return false, nil
	}
	return err == nil, err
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
