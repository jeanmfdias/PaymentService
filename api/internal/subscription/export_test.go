package subscription

import "time"

// SetClock permite aos testes avançar o tempo real.
func (p *Processor) SetClock(now func() time.Time) { p.now = now }
