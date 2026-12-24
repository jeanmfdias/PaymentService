## AI

Uso de AI com Claude para planejamento, desenvolvimento e principalmente suite de teste e testes de QA. A cada etapa finalizada o agente de QA entrou em ação validando os resultados

## Fluxo da Aplicação

1. Pagamento é criado e salvo no DynamoDB
2. Após é publicado no SQS
3. Para cobrir essa transação, adicionei um *sweeper* que monitora se os pagamentos criados no DynamoDB foram enviados para o SQS, ele atua como garantia, caso o POST do pagamento salvar no DynamoDB e não publicar no SQS
4. Worker Consumer pega a mensagem no SQS e processa no Gateway

## Validação do pedido

Estes pedidos recebem `400` e nada é gravado:

- **`Idempotency-Key` fora do ASCII imprimível ou com mais de 255 caracteres:** bytes inválidos em UTF-8 viram todos o mesmo caractere ao serem gravados, e chaves diferentes se confundiriam. Em troca, chaves com acento não são aceitas.
- **Campo desconhecido ou repetido no JSON:** um nome digitado errado seria ignorado, e em `amount` seguido de `AMOUNT` valeria o último, em silêncio. Em troca, o cliente não pode mandar campos extras.

## Modelo de dados no DynamoDB

Uma única tabela, `payments`, com chave `PK` + `SK` e cobrança por requisição. O serviço cria a tabela ao subir.

### Itens

| Item | `PK` | `SK` | Atributos |
| --- | --- | --- | --- |
| Pagamento | `PAY#<id>` | `META` | `ID`, `Status`, `Amount`, `Currency`, `CardToken`, `CustomerRef`, `RefundedAmount`, `CreatedAt`, `DuePK`, `DueSK`, `LeaseToken`, `LeaseUntil` |
| Tentativa | `PAY#<id>` | `ATT#<n>`, com 4 dígitos | `ID`, `Gateway`, `Status`, `DeclineCode`, `ProviderReference`, `CreatedAt`, `SentAt` |
| Idempotência | `IDEM#<escopo>#<chave>` | `META` | `Scope`, `Key`, `RequestHash`, `ResourceID`, `CreatedAt` |

- Valores são inteiros em centavos. Datas são texto em UTC com largura fixa, para que a ordem alfabética seja a ordem do tempo.
- As tentativas ficam na partição do pagamento, para que uma só consulta traga tudo. O id é fixo (`att_<pagamento>_<n>`) e serve de `Idempotency-Key` no Atlas.
- O escopo (`payment`) permite usar a mesma chave em operações diferentes, como um pagamento e um estorno.
- `RequestHash` é o SHA-256 dos campos já decodificados: espaços e ordem do JSON não mudam o pedido.
- As chaves de idempotência não expiram. A tabela cresce, mas uma repetição tardia nunca vira nova cobrança.

### Índice `due-index`

| Chave | Valor |
| --- | --- |
| `DuePK` | `DUE#<0 a 7>`, calculado do id do pagamento |
| `DueSK` | quando o pagamento deve voltar para a fila: 30 segundos após a criação, no fim da posse de um worker ou na próxima consulta de um resultado desconhecido |

O índice permite achar, sem `Scan`, os pagamentos gravados que não chegaram à fila. Ele é esparso: só contém itens com `DuePK` e `DueSK`. As 8 partições evitam concentrar todas as criações em uma só, e em troca a busca precisa de 8 consultas. Ele projeta apenas as chaves. A cada 10 segundos, o serviço consulta o índice, adia `DueSK` em 2 minutos e republica o pagamento na fila.

### Consultas

| Necessidade | Usada por | Operação | Consistência |
| --- | --- | --- | --- |
| Pagamento com as tentativas | `GET /v1/payments/{id}` e repetição do `POST` | `Query` em `PK = PAY#<id>` | Forte |
| Dono de uma `Idempotency-Key` | `POST /v1/payments`, quando a chave já existe | `GetItem` em `IDEM#<escopo>#<chave>` | Forte |
| Pagamentos parados | Republicação na fila | `Query` no `due-index`, por partição, com `DueSK <= agora` | Eventual |

### Escrita condicional e transação

O `POST /v1/payments` usa `TransactWriteItems` para gravar a chave de idempotência e o pagamento, os dois com `attribute_not_exists(PK)`.

- **Por que transação:** uma chave sem pagamento prenderia o cliente, e um pagamento sem chave permitiria criar outro.
- **Por que condição:** entre chamadas simultâneas com a mesma chave, só uma grava. As outras leem o registro vencedor: com o mesmo hash, recebem o mesmo pagamento, no estado atual; com outro, `409`.
- **Conflito entre transações:** é repetido até 10 vezes, com espera crescente.

A republicação usa `UpdateItem` para adiar `DueSK`, só se ele ainda tiver o valor lido no índice. Assim, entre várias réplicas, só uma republica. O adiamento vem antes da publicação: se o processo morrer entre os dois, o pagamento vence de novo.

O worker faz três escritas por cobrança:

1. **Posse:** `UpdateItem` grava `LeaseToken` e `LeaseUntil` (30 segundos), só se o pagamento estiver pendente e sem dono. Evita trabalho repetido.
2. **Tentativa:** uma transação a grava como `SENDING` antes de chamar o gateway, só se a posse ainda for do worker. Se ele morrer depois disso, o próximo consulta o gateway antes de cobrar.
3. **Resultado:** uma transação atualiza pagamento e tentativa juntos, também só com a posse. No estado final, remove `DuePK` e `DueSK`, e o pagamento sai do índice.

Antes de reenviar uma cobrança sem resposta, uma transação grava `SentAt`. Se o reenvio for recusado como "não processado", o pagamento continua `UNKNOWN` até passarem 2 minutos entre um envio e o seguinte, porque o envio anterior ainda pode virar cobrança. O prazo é uma suposição: o contrato do gateway não informa esse limite.

A exceção é a cobrança que o gateway já aceitou, ou seja, que tem `ProviderReference`: um "não processado" nunca a encerra, por mais tempo que passe. Em troca, ela pode ficar em `UNKNOWN` sem fim se o gateway deixar de reconhecê-la, e alguém precisará investigar.

A posse sozinha não impede a cobrança dupla, porque pode vencer com um worker congelado. Quem impede é o id fixo da tentativa, que o Atlas cobra uma única vez.

### Onde a leitura pode estar desatualizada

Só no `due-index`, porque índices globais não aceitam leitura forte. Um pagamento pode aparecer com atraso ou continuar listado depois de resolvido. Por isso o índice só aponta candidatos, e a escrita condicional na tabela confirma cada um antes de republicar.
