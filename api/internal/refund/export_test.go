package refund

import "time"

// SetClock permite aos testes vencer uma posse sem esperar.
func (s *Processor) SetClock(now func() time.Time) { s.now = now }

// SetWait permite aos testes não esperar pela resposta quando o aviso chega.
func (l *Ledger) SetWait(d time.Duration) { l.wait = d }
