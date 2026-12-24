// Package idempotency liga uma Idempotency-Key ao recurso que ela criou.
package idempotency

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const maxKeyLength = 255

var (
	ErrInvalidKey = errors.New("Idempotency-Key é obrigatória e aceita até 255 caracteres ASCII imprimíveis")
	// ErrKeyReused indica a mesma chave com outro corpo.
	ErrKeyReused = errors.New("Idempotency-Key já usada com outro corpo")
)

// Record é a primeira utilização de uma chave. Scope separa as operações: a
// mesma chave pode ser usada em um pagamento e em um estorno.
type Record struct {
	Scope       string
	Key         string
	RequestHash string
	ResourceID  string
	CreatedAt   time.Time
}

// NewRecord calcula o hash sobre os campos já decodificados, e não sobre os
// bytes recebidos: espaços e ordem dos campos no JSON não mudam o pedido.
func NewRecord(scope, key, resourceID string, request any, now time.Time) (Record, error) {
	if !validKey(key) {
		return Record{}, ErrInvalidKey
	}
	body, err := json.Marshal(request)
	if err != nil {
		return Record{}, fmt.Errorf("calcular hash do pedido: %w", err)
	}
	sum := sha256.Sum256(body)
	return Record{Scope: scope, Key: key, RequestHash: hex.EncodeToString(sum[:]), ResourceID: resourceID, CreatedAt: now}, nil
}

// validKey só aceita ASCII imprimível. O DynamoDB guarda texto em UTF-8, e bytes
// inválidos virariam todos o mesmo caractere: chaves diferentes se confundiriam.
func validKey(key string) bool {
	if key == "" || len(key) > maxKeyLength {
		return false
	}
	for i := range len(key) {
		if key[i] < ' ' || key[i] > '~' {
			return false
		}
	}
	return true
}
