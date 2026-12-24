package gateway

import (
	"testing"

	"desafio/api/internal/config"
)

func TestNewCascade(t *testing.T) {
	atlas := config.Gateway{Name: "atlas", URL: "http://atlas", Key: "k"}
	boreal := config.Gateway{Name: "boreal", URL: "http://boreal", Key: "k"}

	for _, order := range [][]config.Gateway{{atlas, boreal}, {boreal, atlas}, {boreal}} {
		cascade, err := NewCascade(order)
		if err != nil {
			t.Fatal(err)
		}
		if len(cascade) != len(order) {
			t.Fatalf("%d gateways, esperava %d", len(cascade), len(order))
		}
		for i := range order {
			if cascade[i].Name() != order[i].Name {
				t.Fatalf("posição %d = %s, esperava %s", i, cascade[i].Name(), order[i].Name)
			}
		}
	}

	for name, invalid := range map[string][]config.Gateway{
		"vazia":       nil,
		"inexistente": {{Name: "outro", URL: "http://x", Key: "k"}},
		"repetido":    {atlas, atlas},
		"sem chave":   {{Name: "atlas", URL: "http://atlas"}},
	} {
		if _, err := NewCascade(invalid); err == nil {
			t.Errorf("lista %s foi aceita", name)
		}
	}
}
