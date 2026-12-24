package payment

import "slices"

// Motivos de recusa que o domínio conhece. Cada gateway traduz os seus.
const (
	DeclineInsufficientFunds = "insufficient_funds"
	DeclineStolenCard        = "stolen_card"
	DeclineDoNotHonor        = "do_not_honor"
)

// tryNextOnDecline são as recusas em que vale tentar o próximo gateway. As que
// não estão aqui, conhecidas ou não, encerram o pagamento.
var tryNextOnDecline = map[string]bool{
	DeclineDoNotHonor: true,
}

// Cascade é a lista de gateways, na ordem em que devem ser tentados.
type Cascade []Gateway

// allowsNext diz se o resultado permite cobrar em outro gateway. Só quando é
// certo que este não cobrou.
func allowsNext(r ChargeResult) bool {
	return r.Outcome == OutcomeNotProcessed || r.Outcome == OutcomeDeclined && tryNextOnDecline[r.DeclineCode]
}

// next devolve o primeiro gateway da ordem que ainda não foi tentado.
func (c Cascade) next(attempts []Attempt) (Gateway, bool) {
	for _, g := range c {
		if !slices.ContainsFunc(attempts, func(a Attempt) bool { return a.Gateway == g.Name() }) {
			return g, true
		}
	}
	return nil, false
}

func (c Cascade) byName(name string) (Gateway, bool) {
	i := slices.IndexFunc(c, func(g Gateway) bool { return g.Name() == name })
	if i < 0 {
		return nil, false
	}
	return c[i], true
}
