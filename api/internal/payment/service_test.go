package payment

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"desafio/api/internal/idempotency"
	"desafio/api/internal/work"
)

// O limite é de caracteres, e não de bytes: um nome com acento usa mais bytes.
func TestFieldLimitCountsCharacters(t *testing.T) {
	for name, set := range map[string]func(*CreateInput, string){
		"cardToken":   func(in *CreateInput, v string) { in.CardToken = v },
		"customerRef": func(in *CreateInput, v string) { in.CustomerRef = v },
	} {
		in := CreateInput{Amount: 1, Currency: "USD", CardToken: "tok_ok", CustomerRef: "cli_1"}
		set(&in, strings.Repeat("ã", 255))
		if err := in.Validate(); err != nil {
			t.Errorf("%s com 255 caracteres: %v", name, err)
		}
		set(&in, strings.Repeat("ã", 256))
		if err := in.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s com 256 caracteres: erro = %v, esperava ErrInvalid", name, err)
		}
	}
}

// O repositório é nil de propósito: pedido inválido não pode chegar ao banco.
func TestCreateRejectsInvalidRequest(t *testing.T) {
	valid := CreateInput{Amount: 1050, Currency: "USD", CardToken: "tok_ok", CustomerRef: "cli_123"}
	cases := map[string]struct {
		key    string
		change func(*CreateInput)
		want   error
	}{
		"valor zero":         {"k", func(in *CreateInput) { in.Amount = 0 }, ErrInvalid},
		"valor negativo":     {"k", func(in *CreateInput) { in.Amount = -1 }, ErrInvalid},
		"valor alto demais":  {"k", func(in *CreateInput) { in.Amount = maxAmount + 1 }, ErrInvalid},
		"moeda sem centavos": {"k", func(in *CreateInput) { in.Currency = "JPY" }, ErrInvalid},
		"sem cartão":         {"k", func(in *CreateInput) { in.CardToken = "" }, ErrInvalid},
		"sem cliente":        {"k", func(in *CreateInput) { in.CustomerRef = "" }, ErrInvalid},
		"sem chave":          {"", func(*CreateInput) {}, idempotency.ErrInvalidKey},
		"cartão em branco":   {"k", func(in *CreateInput) { in.CardToken = " \t" }, ErrInvalid},
		"cliente em branco":  {"k", func(in *CreateInput) { in.CustomerRef = "  " }, ErrInvalid},
		// Bytes assim viram todos o mesmo caractere no DynamoDB, e chaves
		// diferentes passariam a ser uma só.
		"chave em latin-1":   {"jos\xe9", func(*CreateInput) {}, idempotency.ErrInvalidKey},
		"chave com acento":   {"josé", func(*CreateInput) {}, idempotency.ErrInvalidKey},
		"chave com controle": {"k\x01", func(*CreateInput) {}, idempotency.ErrInvalidKey},
		"chave longa demais": {strings.Repeat("k", 256), func(*CreateInput) {}, idempotency.ErrInvalidKey},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			in := valid
			tc.change(&in)
			if _, err := NewService(nil, nil, nil).Create(context.Background(), tc.key, in); !errors.Is(err, tc.want) {
				t.Fatalf("erro = %v, esperava %v", err, tc.want)
			}
		})
	}
}

// firstKey guarda só a primeira chave, como o banco faria.
type firstKey struct {
	Repository
	saved *idempotency.Record
}

func (r *firstKey) Create(_ context.Context, _ Payment, rec idempotency.Record) (idempotency.Record, error) {
	if r.saved == nil {
		r.saved = &rec
	}
	return *r.saved, nil
}

func (r *firstKey) Get(_ context.Context, id string) (Payment, error) { return Payment{ID: id}, nil }

type brokenQueue struct{}

func (brokenQueue) Publish(context.Context, work.Due) error { return errors.New("fila fora do ar") }

// O rastro de um pagamento começa na API, mesmo que a fila falhe em seguida. Uma
// repetição não cria nada, e por isso não é registrada como criação.
func TestCreateIsLoggedOnce(t *testing.T) {
	var logs bytes.Buffer
	svc := NewService(&firstKey{}, brokenQueue{}, slog.New(slog.NewJSONHandler(&logs, nil)))
	in := CreateInput{Amount: 1050, Currency: "USD", CardToken: "tok_segredo", CustomerRef: "cli_segredo"}
	var p Payment
	for range 2 {
		var err error
		if p, err = svc.Create(context.Background(), "chave_segredo", in); err != nil {
			t.Fatal(err)
		}
	}
	created := 0
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var entry struct {
			Msg, PaymentID, Currency string
			Amount                   int64
		}
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatal(err)
		}
		if entry.Msg == "pagamento criado" {
			created++
			if entry.PaymentID != p.ID || entry.Amount != 1050 || entry.Currency != "USD" {
				t.Errorf("log = %s", line)
			}
		}
	}
	if created != 1 {
		t.Errorf("%d registros de criação, esperava 1: %s", created, logs.String())
	}
	if strings.Contains(logs.String(), "segredo") {
		t.Errorf("dado sensível no log: %s", logs.String())
	}
}
