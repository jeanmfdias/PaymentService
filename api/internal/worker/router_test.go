package worker

import (
	"context"
	"testing"
)

func TestRouterChoosesByPrefix(t *testing.T) {
	var got string
	record := func(name string) Processor {
		return processFunc(func(_ context.Context, id string) error { got = name + " " + id; return nil })
	}
	router := Router{"pay_": record("pagamento"), "ref_": record("estorno"), "sub_": record("assinatura")}
	for id, want := range map[string]string{"pay_1": "pagamento pay_1", "ref_1_2": "estorno ref_1_2", "sub_1": "assinatura sub_1"} {
		if err := router.Process(context.Background(), id); err != nil || got != want {
			t.Errorf("%s: %q, %v", id, got, err)
		}
	}
	if err := router.Process(context.Background(), "outro"); err == nil {
		t.Error("um id desconhecido precisa falhar, e não sumir da fila")
	}
}
