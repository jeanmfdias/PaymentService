package payment

import "time"

// SetClock permite aos testes vencer uma posse sem esperar.
func (s *Processor) SetClock(now func() time.Time) { s.now = now }
