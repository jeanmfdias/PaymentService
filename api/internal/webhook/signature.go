// Package webhook recebe os avisos dos gateways: confere a assinatura e aplica o
// efeito de cada evento.
package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Um aviso assinado há mais tempo que isto pode ser cópia de um antigo. O
// gateway assina de novo a cada tentativa.
const maxSignatureAge = 5 * time.Minute

// Verifier diz se o corpo, exatamente como chegou, foi assinado pelo gateway.
type Verifier func(h http.Header, body []byte, now time.Time) bool

// Atlas assina "<t>.<corpo>" e manda Atlas-Signature: t=<unix>,v1=<hex>.
func Atlas(secret string) Verifier {
	return func(h http.Header, body []byte, now time.Time) bool {
		var timestamp string
		var signatures []string
		for _, part := range strings.Split(h.Get("Atlas-Signature"), ",") {
			switch name, value, _ := strings.Cut(strings.TrimSpace(part), "="); name {
			case "t":
				timestamp = value
			case "v1":
				signatures = append(signatures, value)
			}
		}
		unix, err := strconv.ParseInt(timestamp, 10, 64)
		if err != nil || now.Sub(time.Unix(unix, 0)).Abs() > maxSignatureAge {
			return false
		}
		for _, signature := range signatures {
			if signed(secret, signature, []byte(timestamp+"."), body) {
				return true
			}
		}
		return false
	}
}

// Boreal assina só o corpo, sem hora: um aviso antigo pode ser repetido. Isso não
// causa dano porque aplicar de novo o mesmo evento não muda nada.
func Boreal(secret string) Verifier {
	return func(h http.Header, body []byte, _ time.Time) bool {
		return signed(secret, h.Get("X-Boreal-Signature"), body)
	}
}

func signed(secret, signature string, parts ...[]byte) bool {
	got, err := hex.DecodeString(signature)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	for _, part := range parts {
		mac.Write(part)
	}
	return hmac.Equal(got, mac.Sum(nil)) // tempo constante
}

// NewVerifiers exige todos os segredos: com um segredo vazio, qualquer um
// conseguiria assinar.
func NewVerifiers(secrets map[string]string) (map[string]Verifier, error) {
	verifiers := map[string]Verifier{}
	for name, build := range map[string]func(string) Verifier{"atlas": Atlas, "boreal": Boreal} {
		if secrets[name] == "" {
			return nil, fmt.Errorf("falta o segredo de webhook do gateway %q", name)
		}
		verifiers[name] = build(secrets[name])
	}
	return verifiers, nil
}
