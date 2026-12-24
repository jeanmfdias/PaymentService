## AI

Uso de AI com Claude para planejamento, desenvolvimento e principalmente suite de teste e testes de QA. A cada etapa finalizada o agente de QA entrou em ação validando os resultados

## Fluxo da Aplicação

1. Pagamento é criado e salvo no DynamoDB
2. Após é publicado no SQS
3. Para cobrir essa transação, adicionei um *sweeper* que monitora se os pagamentos criados no DynamoDB foram enviados para o SQS, ele atua como garantia, caso o POST do pagamento salvar no DynamoDB e não publicar no SQS
4. Worker Consumer pega a mensagem no SQS e processa no Gateway

## Cascata de gateways

A ordem de execução dos Gateway é definido a partir da variável de ambiente `GATEWAY_ORDER` e no `registry.go` é montado a lista de execução

## Webhooks e estorno

- O webhook de aprovação captura o pagamento na hora e tira a posse do worker. Cada estorno do gateway conta uma vez no saldo, pelo id dele, venha pela resposta, pelo webhook ou do painel.
- O pedido de estorno reserva o saldo com escrita condicional no DynamoDB, e por isso a soma nunca passa do capturado.
- No Boreal, um estorno sem resposta nunca é reenviado, porque ele não tem idempotência nem consulta de estornos. Abri mão da resolução automática: se o webhook também se perder, o estorno fica em `PROCESSING` e um log de erro pede conferência no painel.

## Modelo de dados no DynamoDB

### Items

| Item | `PK` | `SK` | Atributos |
| --- | --- | --- | --- |
| Pagamento | `PAY#<id>` | `META` | `ID`, `Status`, `Amount`, `Currency`, `CardToken`, `CustomerRef`, `RefundedAmount`, `RefundCommitted`, `CreatedAt`, `DuePK`, `DueSK`, `LeaseToken`, `LeaseUntil` |
| Tentativa | `PAY#<id>` | `ATT#<n>`, com 4 dígitos | `ID`, `Gateway`, `Status`, `DeclineCode`, `ProviderReference`, `CreatedAt`, `SentAt`, `Accepted` |
| Estorno | `PAY#<id>` | `REF#<id do estorno>` | `ID`, `PaymentID`, `Amount`, `Status`, `Gateway`, `ChargeReference`, `ProviderReference`, `CreatedAt`, `SentAt`, `KnownNotices`, `DuePK`, `DueSK`, `LeaseToken`, `LeaseUntil` |
| Estorno contado | `PAY#<id>` | `PROV#<id no gateway>` | `Reference`, `Amount`, `RefundID`, `CreatedAt` |
| Idempotência | `IDEM#<escopo>#<chave>` | `META` | `Scope`, `Key`, `RequestHash`, `ResourceID`, `CreatedAt` |

### Onde a leitura pode estar desatualizada

Só no `due-index`, porque índices globais não aceitam leitura forte. Um pagamento pode aparecer com atraso ou continuar listado depois de resolvido. Por isso o índice só aponta candidatos, e a escrita condicional na tabela confirma cada um antes de republicar.
