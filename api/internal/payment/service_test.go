package payment

import (
	"context"
	"errors"
	"strings"
	"testing"

	"desafio/api/internal/idempotency"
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
