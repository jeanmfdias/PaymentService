package gateway

import (
	"fmt"
	"slices"

	"desafio/api/internal/config"
	"desafio/api/internal/payment"
	"desafio/api/internal/refund"
)

// Client é tudo o que um gateway precisa fazer: cobrar e estornar.
type Client interface {
	payment.Gateway
	refund.Gateway
}

// constructors tem uma linha por gateway. Um novo entra aqui e em
// GATEWAY_ORDER, sem mexer na cascata.
var constructors = map[string]func(config.Gateway) Client{
	"atlas":  func(c config.Gateway) Client { return NewAtlas(c.URL, c.Key, Timeout) },
	"boreal": func(c config.Gateway) Client { return NewBoreal(c.URL, c.Key, Timeout) },
}

// New monta os gateways na ordem configurada: a da cascata e a lista dos que
// podem estornar.
func New(gateways []config.Gateway) (payment.Cascade, []refund.Gateway, error) {
	var cascade payment.Cascade
	var refunders []refund.Gateway
	for i, c := range gateways {
		build, ok := constructors[c.Name]
		if !ok {
			return nil, nil, fmt.Errorf("gateway %q não existe", c.Name)
		}
		if slices.ContainsFunc(gateways[:i], func(o config.Gateway) bool { return o.Name == c.Name }) {
			return nil, nil, fmt.Errorf("gateway %q repetido", c.Name)
		}
		if c.URL == "" || c.Key == "" {
			return nil, nil, fmt.Errorf("gateway %q sem URL ou chave", c.Name)
		}
		client := build(c)
		cascade, refunders = append(cascade, client), append(refunders, client)
	}
	if len(cascade) == 0 {
		return nil, nil, fmt.Errorf("nenhum gateway configurado")
	}
	return cascade, refunders, nil
}
