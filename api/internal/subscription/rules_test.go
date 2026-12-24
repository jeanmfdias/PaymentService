package subscription

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"desafio/api/internal/payment"
)

// A recusa pode vir horas depois de abrir a cobrança, se o resultado era
// desconhecido. Só os segundos normais da fila e do gateway são ignorados.
func TestDeclinedAt(t *testing.T) {
	due := time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct{ opened, took, want time.Duration }{
		"na hora":           {0, 0, 0},
		"segundos normais":  {3 * time.Second, 12 * time.Second, 0},
		"rodou tarde":       {5*time.Hour + 30*time.Second, time.Second, 5*time.Hour + 30*time.Second},
		"resposta demorada": {time.Second, 3*time.Hour + time.Second, 3 * time.Hour},
		"relógio atrasado":  {0, -time.Hour, 0},
	} {
		created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) // o tempo real não é o do calendário
		c := Charge{DueAt: due, OpenedAt: due.Add(tc.opened)}
		p := payment.Payment{CreatedAt: created, ConcludedAt: created.Add(tc.took)}
		if got := declinedAt(c, p); !got.Equal(due.Add(tc.want)) {
			t.Errorf("%s: recusa em %v, esperava %v", name, got, due.Add(tc.want))
		}
	}
}

// Cada recusa diz o que está errado. O repositório é nil de propósito: uma data
// inválida não chega ao banco.
func TestRunRenewalsRejectsDate(t *testing.T) {
	p := NewProcessor(nil, nil, nil, slog.New(slog.DiscardHandler))
	for name, tc := range map[string]struct {
		until time.Time
		want  string
	}{
		"ausente":         {time.Time{}, "obrigatório"},
		"distante demais": {time.Date(9001, 1, 1, 0, 0, 0, 0, time.UTC), "ano 9000"},
	} {
		_, err := p.RunRenewals(context.Background(), tc.until)
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: erro = %v, esperava %q", name, err, tc.want)
		}
	}
}
