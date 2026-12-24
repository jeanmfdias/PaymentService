## 1. Modelo de dados no DynamoDB:

### Items

| Item | `PK` | `SK` | Atributos |
| --- | --- | --- | --- |
| Pagamento | `PAY#<id>` | `META` | `ID`, `Status`, `Amount`, `Currency`, `CardToken`, `CustomerRef`, `RefundedAmount`, `RefundCommitted`, `CreatedAt`, `ConcludedAt`, `SubscriptionID`, `DuePK`, `DueSK`, `LeaseToken`, `LeaseUntil` |
| Tentativa | `PAY#<id>` | `ATT#<n>`, com 4 dígitos | `ID`, `Gateway`, `Status`, `DeclineCode`, `ProviderReference`, `CreatedAt`, `SentAt`, `Accepted` |
| Estorno | `PAY#<id>` | `REF#<id do estorno>` | `ID`, `PaymentID`, `Amount`, `Status`, `Gateway`, `ChargeReference`, `ProviderReference`, `CreatedAt`, `SentAt`, `KnownNotices`, `DuePK`, `DueSK`, `LeaseToken`, `LeaseUntil` |
| Estorno contado | `PAY#<id>` | `PROV#<id no gateway>` | `Reference`, `Amount`, `RefundID`, `CreatedAt` |
| Assinatura | `SUB#<id>` | `META` | `ID`, `Status`, `Amount`, `Currency`, `CardToken`, `CustomerRef`, `IntervalDays`, `NextChargeAt`, `Cycle`, `CycleDueAt`, `FirstDeclinedAt`, `Charging`, `RunUntil`, `CreatedAt`, `Version`, `DuePK`, `DueSK` |
| Cobrança de assinatura | `SUB#<id>` | `CHG#<ciclo>#<tentativa>` | `Cycle`, `Try`, `PaymentID`, `DueAt`, `OpenedAt` |
| Idempotência | `IDEM#<escopo>#<chave>` | `META` | `Scope`, `Key`, `RequestHash`, `ResourceID`, `CreatedAt` |

### Índice `due-index`

| Chave | Valor |
| --- | --- |
| `DuePK` | `DUE#<0 a 7>`, calculado do id do pagamento, do estorno ou da assinatura |
| `DueSK` | quando ele deve voltar para a fila: 30 segundos após a criação, no fim da posse de um worker ou na próxima consulta de um resultado desconhecido. Na assinatura, o próximo vencimento ou a conferência de uma cobrança aberta |

### Consultas

| Necessidade | Usada por | Operação | Consistência |
| --- | --- | --- | --- |
| Pagamento com as tentativas | `GET /v1/payments/{id}`, repetição do `POST` e webhooks | `Query` em `PK = PAY#<id>`, `SK <= META` | Forte |
| Estorno | `GET /v1/refunds/{id}` e worker | `GetItem` em `PAY#<id>`, `REF#<id>` | Forte |
| Estornos pendentes de um pagamento | Webhook de estorno e resposta perdida | `Query` em `PK = PAY#<id>`, prefixo `REF#` | Forte |
| Avisos sem dono | Resposta perdida no Boreal | `Query` em `PK = PAY#<id>`, prefixo `PROV#` | Forte |
| Dono de uma `Idempotency-Key` | Os `POST`, quando a chave já existe | `GetItem` em `IDEM#<escopo>#<chave>` | Forte |
| Assinatura com as cobranças | `GET /v1/subscriptions/{id}`, repetição do `POST` e worker | `Query` em `PK = SUB#<id>` | Forte |
| Assinaturas vencidas até uma data | `run-renewals` | `Query` no `due-index`, por partição, todas as páginas | Eventual |
| Trabalho parado ou vencido | Republicação na fila | `Query` no `due-index`, por partição, com `DueSK <= agora` | Eventual |

### Escrita condicional e Transação

| Situação | Condição |
| --- | --- |
| Criar pagamento, estorno ou assinatura	| A chave de idempotência ainda não existe	|
| Worker assumir um pagamento ou estorno	| Está pendente e sem dono, ou a posse venceu	|
| Gravar a tentativa antes de cobrar, e o resultado depois	| A posse ainda é deste worker	| 
| Pedir estorno	| Reservado + pedido ≤ valor capturado | 
| Contar um estorno do gateway	| O id dele ainda não foi contado	| 
| Webhook de aprovação | O pagamento ainda não está capturado | 
| Avançar a assinatura	| A Version é a mesma que foi lida	|
| Varredura republicar | O vencimento ainda é o que foi lido | 

### Onde a leitura pode estar desatualizada

Só no `due-index`, porque índices globais não aceitam leitura forte. Um pagamento pode aparecer com atraso ou continuar listado depois de resolvido. Por isso o índice só aponta candidatos, e a escrita condicional na tabela confirma cada um antes de republicar.

Mais detalhes sobre o DynamoDB em [README.md da API](api/README.md)

## 2. As três decisões:

| Decisão | Do que abrimos mão |
| --- | --- |
| Dúvida nunca vira nova cobrança: primeiro consulta o mesmo gateway | Velocidade pois no Boreal reenviar espera 2 minutos, e um estorno pode depender de uma pessoa. |
| O DynamoDB é a verdade e a fila só avisa; a varredura recupera o que se perdeu | Mais escritas por pagamento, e cerca de 40s para recuperar uma mensagem perdida |
| O estorno reserva o saldo antes de chamar o gateway | Um pedido válido pode receber `422` por um tempo até o gateway responder |

## 3. Métricas e alertas do primeiro dia:

| Alerta | O que fazer |
| --- | --- |
| Qualquer log de cobrança em dobro | Estornar no painel a cobrança que não vale |
| Mensagem na DLQ | Ver o erro, corrigir e reenviar. O pagamento não se perde, porque a varredura continua a republicá-lo. |
| Pagamento em `UNKNOWN` há mais de 15 min | Conferir no painel do gateway |
| Estorno sem confirmação | Conferir no painel e fazer por lá se não saiu |
| Queda na aprovação ou aumento de timeout por gateway | Trocar `GATEWAY_ORDER`, sem retirar o gateway da lista |
| Item vencido mais antigo no índice passando de 5 min | Ver se há worker no ar e aumentar a quantidade |
| Muitos webhooks recusados por assinatura | Conferir o segredo; se estiver certo, tratar como ataque |

## 4. O que quebra primeiro com 100 vezes mais volume:

1. **Fila FIFO:** está no modo padrão, limitado pela AWS a cerca de 300 chamadas por segundo por operação, sem lotes. A solução é o modo de alta vazão, que combina com o nosso grupo por pagamento, e apagar em lote.
2. **Varredura:** republica cerca de 80 itens por segundo. Com muitas assinaturas vencendo juntas, atrasa. A solução é paginar e separar as assinaturas.
3. **Workers:** cada um processa 20 trabalhos por vez. Aumentar a quantidade resolve até o limite dos gateways.

## 5. O que ficou de fora:

- conciliação diária com os gateways;
- métricas implementadas;
- expiração das chaves de idempotência;
- autenticação da API;
- reativação de assinatura;
