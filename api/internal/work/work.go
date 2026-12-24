// Package work reúne o que pagamentos, estornos e assinaturas têm em comum como
// trabalho pendente: vencimento, posse por um worker e volta para a fila.
package work

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"time"
)

const (
	// ProcessTimeout limita um processamento: uma consulta e uma cobrança
	// por gateway, de até 5 s cada, mais as escritas. A ordem importa:
	// ProcessTimeout < LeaseDuration < visibility timeout da fila (60 s).
	ProcessTimeout = 30 * time.Second
	LeaseDuration  = 40 * time.Second

	// DispatchGrace é a folga para a publicação normal acontecer antes de o
	// trabalho ser tratado como esquecido.
	DispatchGrace = 30 * time.Second

	// SettleTime é quanto um envio sem resposta ainda pode ter efeito no
	// gateway. É uma suposição folgada: nossas chamadas desistem em 5 s.
	SettleTime = 2 * time.Minute

	minRecheckDelay = 10 * time.Second
	maxRecheckDelay = 10 * time.Minute

	publishTimeout = 3 * time.Second
)

// ErrLeaseLost indica que o trabalho já não é deste worker: outro o assumiu, ou
// um webhook o concluiu.
var ErrLeaseLost = errors.New("o trabalho não é mais deste worker")

// Due é um trabalho pendente e o momento em que ele vence. O prefixo do ID diz se
// é pagamento, estorno ou assinatura.
type Due struct {
	ID string
	At time.Time
}

// Publisher avisa o worker de que há algo a processar.
type Publisher interface {
	Publish(ctx context.Context, due Due) error
}

// Lease é a posse temporária de um trabalho por um worker. Ela evita trabalho
// repetido, mas não é o que impede o efeito em dobro: isso vem do envio gravado
// antes de cada chamada ao gateway.
type Lease struct {
	ID    string
	Token string
	Until time.Time
}

func NewLease(id string, now time.Time) Lease {
	return Lease{ID: id, Token: rand.Text(), Until: now.Add(LeaseDuration)}
}

// RecheckAt espera o mesmo tempo que o trabalho já tem de vida, dentro dos
// limites. O efeito é dobrar o intervalo a cada consulta, sem um contador.
func RecheckAt(createdAt, now time.Time) time.Time {
	return now.Add(min(max(now.Sub(createdAt), minRecheckDelay), maxRecheckDelay))
}

// Now é a hora na precisão em que o banco a guarda.
func Now(clock func() time.Time) time.Time { return clock().UTC().Truncate(time.Millisecond) }

// Dispatch publica um trabalho já gravado. A falha não é erro para quem pediu:
// Redispatcher o publica quando ele vencer.
func Dispatch(ctx context.Context, publisher Publisher, log *slog.Logger, due Due) {
	// Se o cliente desconectar, a publicação ainda vale a pena.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), publishTimeout)
	defer cancel()
	if err := publisher.Publish(ctx, due); err != nil {
		log.WarnContext(ctx, "não publicado, será republicado", "id", due.ID, "error", err)
	}
}
