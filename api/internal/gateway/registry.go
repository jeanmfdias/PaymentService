package gateway

import (
	"fmt"
	"slices"

	"desafio/api/internal/config"
	"desafio/api/internal/payment"
)

// constructors tem uma linha por gateway. Um novo entra aqui e em
// GATEWAY_ORDER, sem mexer na cascata.
var constructors = map[string]func(config.Gateway) payment.Gateway{
	"atlas":  func(c config.Gateway) payment.Gateway { return NewAtlas(c.URL, c.Key, Timeout) },
	"boreal": func(c config.Gateway) payment.Gateway { return NewBoreal(c.URL, c.Key, Timeout) },
}

// NewCascade monta os gateways na ordem configurada.
func NewCascade(gateways []config.Gateway) (payment.Cascade, error) {
	var cascade payment.Cascade
	for i, c := range gateways {
		build, ok := constructors[c.Name]
		if !ok {
			return nil, fmt.Errorf("gateway %q não existe", c.Name)
		}
		if slices.ContainsFunc(gateways[:i], func(o config.Gateway) bool { return o.Name == c.Name }) {
			return nil, fmt.Errorf("gateway %q repetido", c.Name)
		}
		if c.URL == "" || c.Key == "" {
			return nil, fmt.Errorf("gateway %q sem URL ou chave", c.Name)
		}
		cascade = append(cascade, build(c))
	}
	if len(cascade) == 0 {
		return nil, fmt.Errorf("nenhum gateway configurado")
	}
	return cascade, nil
}
