# API de pagamentos

Serviço em Go que cobra cartões em dois gateways, Atlas e Boreal, estorna o que cobrou e renova assinaturas. Este arquivo descreve como ele funciona hoje: Partes 1 (API, persistência e fila), 2 (gateways e cascata), 3 (webhooks e estorno) e 4 (assinatura) do [desafio](../README.md). O uso de IA e o resumo das decisões estão em [DECISOES.md](../DECISOES.md).

## Como rodar

Tudo roda pelo Docker, a partir da raiz do repositório.

| Para | Comando |
| --- | --- |
| Subir tudo | `docker compose up --build` |
| Rodar os testes, com `-race` | `docker compose run --rm --build testes` |
| Rodar os testes de `legado/` e `simulador/`, com `-race` | `docker compose run --rm testes-raiz` |
| Rodar o lint | `docker compose run --rm lint` |
| Rodar com dois workers | `docker compose up --build --scale worker=2` |

A API responde em `localhost:8080`. A API e o worker criam a tabela e as filas ao subir, em qualquer ordem. O LocalStack e o simulador guardam tudo em memória: se reiniciar um, reinicie o outro, porque o simulador recomeça a numerar as cobranças.

```bash
curl -i localhost:8080/v1/payments -H 'Idempotency-Key: pedido-1' \
  -d '{"amount":1050,"currency":"USD","cardToken":"tok_ok","customerRef":"cli_123"}'
curl localhost:8080/v1/payments/<id>

curl -i localhost:8080/v1/payments/<id>/refunds -H 'Idempotency-Key: estorno-1' -d '{"amount":500}'
curl localhost:8080/v1/refunds/<id do estorno>

curl -i localhost:8080/v1/subscriptions -H 'Idempotency-Key: assinatura-1' \
  -d '{"amount":1050,"currency":"USD","cardToken":"tok_ok","customerRef":"cli_123","intervalDays":30}'
curl localhost:8080/v1/subscriptions/<id da assinatura>
curl localhost:8080/internal/run-renewals -d '{"now":"2027-01-15T12:00:00Z"}'
```

Os cartões de teste estão em [simulador/README.md](../simulador/README.md).

## Rotas

| Rota | Resposta |
| --- | --- |
| `POST /v1/payments` | `202` com `id` e `status`, antes de falar com o gateway. Exige `Idempotency-Key`. |
| `GET /v1/payments/{id}` | `200` com status, valores e tentativas. |
| `POST /v1/payments/{id}/refunds` | `202` com `id` e `status`. Exige `Idempotency-Key`. |
| `GET /v1/refunds/{id}` | `200` com `id`, `paymentId`, `status` e `amount`. |
| `POST /v1/subscriptions` | `201` com a assinatura. Exige `Idempotency-Key`. |
| `GET /v1/subscriptions/{id}` | `200` com `status`, `nextChargeAt` (`null` em `PAST_DUE`), `paymentIds`, valores e intervalo. |
| `POST /internal/run-renewals` | `200` com `processed`, as assinaturas encontradas. Só existe com `RUN_RENEWALS_ENABLED=true`. |
| `POST /webhooks/atlas` e `/webhooks/boreal` | `200` depois de gravar o efeito. |
| `GET /healthz` | `200` se o servidor está no ar. Não testa o banco nem a fila. |

Os erros têm sempre o formato `{"error": {"code": "...", "message": "..."}}`:

| HTTP | `code` | Quando |
| --- | --- | --- |
| `400` | `invalid_request` | Corpo ou valor inválido |
| `400` | `invalid_idempotency_key` | Chave ausente ou inválida |
| `400` | `invalid_event` | Webhook assinado, mas ilegível |
| `401` | `invalid_signature` | Assinatura do webhook ausente, errada ou vencida |
| `404` | `payment_not_found`, `refund_not_found`, `subscription_not_found`, `unknown_gateway` | Não existe |
| `409` | `idempotency_key_reused` | Mesma chave com outro pedido |
| `409` | `payment_not_refundable` | O pagamento não foi capturado |
| `422` | `insufficient_refund_balance` | O estorno passa do saldo disponível |
| `500` | `internal_error` | Falha nossa: repita com a mesma chave |

## Configuração

| Variável | Usada por | Padrão |
| --- | --- | --- |
| `HTTP_ADDR` | API | `:8080` |
| `DYNAMODB_TABLE` | os dois | `payments` |
| `PAYMENTS_QUEUE`, `PAYMENTS_DLQ` | os dois | `payments.fifo`, `payments-dlq.fifo` |
| `GATEWAY_ORDER` | worker | `atlas,boreal` |
| `ATLAS_URL`, `ATLAS_KEY`, `BOREAL_URL`, `BOREAL_KEY` | worker | nenhum: sem eles o worker não sobe |
| `WORKER_CONCURRENCY` | worker | `20` trabalhos ao mesmo tempo |
| `ATLAS_WEBHOOK_SECRET`, `BOREAL_WEBHOOK_SECRET` | API | nenhum: sem eles a API não sobe |
| `LOG_FILE` | os dois | vazio: só a saída padrão |
| `RUN_RENEWALS_ENABLED` | API | `false`. O [compose.yaml](../compose.yaml) local liga. |

O endereço e as credenciais da AWS vêm das variáveis padrão do SDK, como `AWS_ENDPOINT_URL`. Os valores locais estão no [compose.yaml](../compose.yaml).

## O caminho de um pagamento

1. **API:** valida, grava o pagamento e a chave de idempotência em uma transação, publica o id na fila e responde `202`.
2. **Worker:** recebe a mensagem, toma posse do pagamento, grava a tentativa e só então chama o gateway.
3. **Resultado:** a resposta do gateway, uma consulta ou um webhook leva o pagamento ao estado final.
4. **Sweeper:** roda dentro do worker a cada 10 segundos e devolve à fila o que venceu. Ele recupera o pagamento que não chegou à fila e traz de volta os que precisam de nova consulta.

| Status | Significado |
| --- | --- |
| `PROCESSING` | Aguardando o worker ou um resultado pendente do gateway |
| `UNKNOWN` | Pode ter sido cobrado. O worker consulta até saber. |
| `CAPTURED` | Cobrado |
| `DECLINED` | Recusado, sem outro gateway a tentar |
| `PARTIALLY_REFUNDED`, `REFUNDED` | Estornado em parte ou por inteiro |

O estorno segue o mesmo caminho, na mesma fila, e termina em `SUCCEEDED` ou `FAILED`.

## Fila e worker

- **FIFO com um grupo por pagamento, estorno ou assinatura:** um lento não segura os outros. A mensagem leva só o id, nunca o `cardToken`.
- **Deduplicação:** o id inclui o vencimento. Repetir o mesmo envio não duplica a mensagem, e a republicação não é descartada. Ela só economiza trabalho: quem impede a cobrança dupla é o banco.
- **Vagas:** cada worker só busca mensagens para as vagas livres.
- **Tempos:** cada chamada ao gateway expira em 5 s, um processamento em 30 s, a posse em 40 s e a mensagem volta à fila em 60 s. Essa ordem garante que a posse vença antes de a mensagem voltar.
- **Nova consulta:** o intervalo começa em 10 segundos e dobra até 10 minutos.
- **Falha:** depois de 5 entregas sem sucesso, a mensagem vai para a DLQ, onde fica 14 dias. O pagamento não se perde, porque o sweeper continua a republicá-lo.
- **Encerramento:** com `SIGTERM`, o worker para de buscar mensagens e conclui o que começou. O compose espera até 45 segundos. A API para de aceitar conexões e espera até 10 segundos pelas requisições em andamento, e o compose, até 15.

## Organização do código

| Pasta | O que tem |
| --- | --- |
| `cmd/api`, `cmd/worker` | Os dois executáveis: só montam as peças |
| `internal/payment` | Regras de pagamento: criação, cascata, processamento e confirmação por webhook |
| `internal/refund` | Regras de estorno: pedido, processamento e contagem no saldo |
| `internal/subscription` | Regras de assinatura: criação, ciclos, novas tentativas e renovação |
| `internal/webhook` | Assinatura e efeito de cada evento |
| `internal/work` | O que os três têm em comum: vencimento, posse e republicação |
| `internal/idempotency` | Chave e hash do pedido |
| `internal/gateway` | Clientes do Atlas e do Boreal |
| `internal/repository` | Leituras e escritas no DynamoDB |
| `internal/queue`, `internal/worker` | SQS e laço de consumo, sem regra de negócio |
| `internal/httpapi` | Rotas, leitura do JSON e tradução de erros |
| `internal/logging` | Destino dos logs |
| `internal/infra`, `internal/config` | Criação da tabela e das filas, e variáveis de ambiente |

O CI, em [.github/workflows/ci.yml](../.github/workflows/ci.yml), roda o lint e as duas suítes a cada push, com os mesmos comandos do compose. As regras do lint estão em [.golangci.yml](.golangci.yml).

Os testes ficam ao lado do código. Os de concorrência rodam contra o DynamoDB do LocalStack, e os da cascata usam o simulador.

## Validação do pedido

Estes pedidos recebem `400` e nada é gravado:

- **`Idempotency-Key` fora do ASCII imprimível ou com mais de 255 caracteres:** bytes inválidos em UTF-8 viram todos o mesmo caractere ao serem gravados, e chaves diferentes se confundiriam. Em troca, chaves com acento não são aceitas.
- **Campo desconhecido ou repetido no JSON:** um nome digitado errado seria ignorado, e em `amount` seguido de `AMOUNT` valeria o último, em silêncio. Em troca, o cliente não pode mandar campos extras.
- **`amount` fora do intervalo:** inteiro em centavos, maior que zero e até 99.999.999.999.999, o máximo que o Boreal aceita.
- **`currency` diferente de `USD`, `BRL`, `EUR` ou `GBP`:** o Boreal recebe o valor com duas casas decimais, e só entram moedas que usam duas.
- **`cardToken` ou `customerRef` vazio, em branco ou com mais de 255 caracteres.**
- **`intervalDays` fora de 1 a 3650**, na assinatura.

## Cascata de gateways

| O que aconteceu | O que o serviço faz |
| --- | --- |
| Aprovado | `CAPTURED` |
| Saldo insuficiente, cartão roubado ou recusa desconhecida | `DECLINED`, sem tentar outro gateway |
| `do_not_honor` | Tenta o próximo. Sem próximo, `DECLINED` |
| O gateway garante que não processou | Tenta o próximo. Sem próximo, `DECLINED` |
| Pendente (`202` do Atlas) | Continua `PROCESSING` e espera o webhook ou a consulta |
| Não dá para saber se cobrou | `UNKNOWN`, e consulta o mesmo gateway |

- **Onde mudar as regras:** as recusas que passam adiante ficam em `tryNextOnDecline`, em `internal/payment/cascade.go`.
- **Ordem:** variável `GATEWAY_ORDER`, hoje `atlas,boreal`. Um gateway novo implementa cobrança, consulta e estorno e entra na lista em `internal/gateway/registry.go`, sem mexer na cascata. Para receber webhooks, precisa também da conferência de assinatura em `internal/webhook/signature.go` e do segredo em `internal/config/config.go`.
- **Gateway retirado da ordem:** as cobranças em dúvida e os estornos dele ficam parados até ele voltar. Só os webhooks continuam valendo.
- **Dúvida:** o pagamento fica `UNKNOWN` e o worker consulta o mesmo gateway até saber. Nunca passa para o próximo.
- **Atlas:** a consulta vazia permite reenviar na hora, porque a `Idempotency-Key` impede a cobrança dupla.
- **Boreal:** não tem idempotência. A consulta vazia só permite reenviar 2 minutos depois do último envio. Em troca, se o worker cair antes de cobrar no Boreal, o pagamento espera alguns minutos.
- **`503` do Atlas:** só vale como "não processado" com o código de erro no JSON. Um proxy pode responder `503` depois de repassar o pedido.

O que resta de risco no Boreal: um worker que congele por mais de 2 minutos entre a última checagem da posse e o envio, ou um pedido que o Boreal processe depois desse prazo.

## Webhooks

- **Assinatura:** conferida sobre o corpo exato, antes de ler o JSON. Inválida recebe `401`. No Atlas, uma assinatura com mais de 5 minutos também é recusada.
- **Resposta:** `200` só depois de gravar o efeito. Com erro, o gateway tenta de novo.
- **Evento repetido:** não guardamos o `id` do evento. O efeito é que é único: um pagamento é capturado uma vez, e cada estorno conta uma vez pelo id que o gateway lhe deu. Isso cobre também o caso em que a resposta HTTP e o webhook trazem a mesma notícia.
- **`charge.succeeded`:** captura o pagamento na hora e tira a posse do worker. Se ele ainda estiver no meio da cascata, não consegue abrir outra cobrança.
- **`charge.failed`:** só antecipa a consulta. Quem decide o próximo passo é a cascata.
- **`refund.succeeded`:** soma ao saldo e antecipa a consulta de quem espera por ele, inclusive o estorno feito no painel. Se chegar antes da confirmação da cobrança, confirma os dois.
- **Aviso que não bate com o pagamento** (outro valor ou uma segunda cobrança): nada muda, e fica um log de erro.

## Estornos

O pedido reserva o valor no saldo, e o worker chama o gateway que cobrou.

| O que aconteceu | O que fazer |
| --- | --- |
| Estornado | `SUCCEEDED`. A reserva vira valor estornado. |
| Recusado | `FAILED`. A reserva volta ao saldo. |
| O gateway garante que não processou, mas pode funcionar depois | Tenta de novo. |
| Não dá para saber, no Atlas | Reenvia com a mesma `Idempotency-Key`. |
| Não dá para saber, no Boreal | **Nunca reenvia.** Espera o webhook. |

O Boreal não tem idempotência nem consulta de estornos. Se a resposta e o webhook se perderem, ou se o worker cair logo antes de enviar, o estorno fica em `PROCESSING`, com o valor reservado, e depois de 5 minutos gera um log de erro a cada consulta. Uma pessoa confere no painel: se não saiu, faz o estorno por lá, e o webhook conclui o nosso. Preferimos isso a estornar duas vezes.

O webhook não diz qual pedido nosso ele confirma. Por isso ele só soma no saldo, e nunca conclui um estorno sozinho:

- **Quem conclui é a resposta do gateway**, que traz o id do estorno. No Atlas, se ela se perder, o reenvio com a mesma chave devolve o mesmo id.
- **No Boreal, com a resposta perdida**, o worker procura um aviso sem dono, do mesmo valor e que não existia antes do envio. Para isso, o estorno guarda em `KnownNotices` os avisos sem dono que já havia, em vez de comparar horas: a do aviso vem da API e a do envio, do worker. Se o aviso também puder ser de outro estorno igual, enviado há menos de 40 segundos, ele espera. Entre vários avisos, escolhe o que serve a menos estornos, para nenhum ficar sem o seu. Cada aviso conclui um estorno só.
- **Aviso antes da resposta:** o webhook espera até 2 segundos por ela. Se a resposta demorar mais, o valor fica comprometido em dobro até o estorno concluir, e um pedido válido pode receber `422` nesse intervalo. Se a resposta se perder, isso pode passar de um minuto. Preferimos isso a mostrar como feito um estorno que não saiu.

O que resta de dúvida: se a resposta do Boreal se perder e alguém fizer no painel um estorno igual, o nosso é concluído com esse aviso. O saldo continua igual ao do gateway.

## Assinaturas

A assinatura não fala com gateway. A cada vencimento, ela abre um pagamento comum, que segue a mesma fila, a mesma cascata e os mesmos webhooks, e reage ao resultado.

1. **Vencimento:** o sweeper acha a assinatura no `due-index` e a põe na fila. O worker grava juntos a cobrança do ciclo e o pagamento.
2. **Cobrança:** o worker cobra o pagamento como qualquer outro.
3. **Resultado:** ao concluir, o pagamento avisa a assinatura pela fila. Se o aviso se perder, ela confere sozinha: 1 minuto depois de abrir a cobrança e, dali em diante, a cada 2 minutos. Um webhook que aprova a cobrança também grava, na mesma transação, quando acordar a assinatura.

| Resultado do pagamento | O que a assinatura faz |
| --- | --- |
| Capturado | Próximo ciclo em vencimento + `intervalDays`, não importa quando a cobrança rodou |
| Saldo insuficiente ou `do_not_honor` | Tenta 24, 48 e 72 horas depois da primeira recusa. Falhando as três, `PAST_DUE` |
| Cartão roubado | `PAST_DUE` na hora |
| Outra recusa, ou gateways fora do ar | O mesmo calendário de novas tentativas |
| `PROCESSING` ou `UNKNOWN` | Espera. Nunca abre outra cobrança no escuro |

- **Um ciclo, um pagamento por tentativa:** o id do pagamento é fixo (`pay_<assinatura>-<ciclo>-<tentativa>`), e toda escrita exige que a assinatura não tenha mudado desde a leitura. Entre vários workers, só um avança.
- **Aprovação atrasada:** se um pagamento recusado for aprovado depois por webhook, o ciclo está pago e a nova tentativa é cancelada. A transação que abre a tentativa também confere que as anteriores continuam recusadas. Se o ciclo estava em `PAST_DUE`, a assinatura volta a `ACTIVE`.
- **Hora da recusa:** a hora em que a cobrança rodou mais o tempo que ela levou. Atrasos de menos de 1 minuto são ignorados, para as tentativas caírem em 24, 48 e 72 horas exatas.
- **`nextChargeAt`** continua no vencimento atual enquanto a cobrança dele não termina.
- **`PAST_DUE` é final:** não há rota para reativar nem trocar o cartão.
- **Ciclos atrasados:** se o serviço ficar fora por mais de um ciclo, todos os vencidos são cobrados na volta, um de cada vez. O mesmo vale para as novas tentativas que já passaram da hora.

### `POST /internal/run-renewals`

Processa o que venceu até `now`, que pode ser no futuro, até o ano 9000. A resposta sai ao abrir as cobranças. O resultado vem do worker: consulte a assinatura. Se, depois dele, outro ciclo ou tentativa ainda vencer até `now`, segue sozinho. Para ver cada nova tentativa em separado, avance `now` um dia por vez.

A rota não tem autenticação e cobra antes da hora. Fora do ambiente local, deixe-a desligada.

## Modelo de dados no DynamoDB

Uma única tabela, `payments`, com chave `PK` + `SK` e cobrança por requisição. O serviço cria a tabela ao subir.

### Itens

| Item | `PK` | `SK` | Atributos |
| --- | --- | --- | --- |
| Pagamento | `PAY#<id>` | `META` | `ID`, `Status`, `Amount`, `Currency`, `CardToken`, `CustomerRef`, `RefundedAmount`, `RefundCommitted`, `CreatedAt`, `ConcludedAt`, `SubscriptionID`, `DuePK`, `DueSK`, `LeaseToken`, `LeaseUntil` |
| Tentativa | `PAY#<id>` | `ATT#<n>`, com 4 dígitos | `ID`, `Gateway`, `Status`, `DeclineCode`, `ProviderReference`, `CreatedAt`, `SentAt`, `Accepted` |
| Estorno | `PAY#<id>` | `REF#<id do estorno>` | `ID`, `PaymentID`, `Amount`, `Status`, `Gateway`, `ChargeReference`, `ProviderReference`, `CreatedAt`, `SentAt`, `KnownNotices`, `DuePK`, `DueSK`, `LeaseToken`, `LeaseUntil` |
| Estorno contado | `PAY#<id>` | `PROV#<id no gateway>` | `Reference`, `Amount`, `RefundID` (vazio enquanto não tem dono, ou se feito no painel), `CreatedAt` |
| Assinatura | `SUB#<id>` | `META` | `ID`, `Status`, `Amount`, `Currency`, `CardToken`, `CustomerRef`, `IntervalDays`, `NextChargeAt`, `Cycle`, `CycleDueAt`, `FirstDeclinedAt`, `Charging`, `RunUntil`, `CreatedAt`, `Version`, `DuePK`, `DueSK` |
| Cobrança de assinatura | `SUB#<id>` | `CHG#<ciclo>#<tentativa>`, ciclo com 6 dígitos | `Cycle`, `Try`, `PaymentID`, `DueAt`, `OpenedAt` |
| Idempotência | `IDEM#<escopo>#<chave>` | `META` | `Scope`, `Key`, `RequestHash`, `ResourceID`, `CreatedAt` |

- Valores são inteiros em centavos. Datas são texto em UTC com largura fixa, para que a ordem alfabética seja a ordem do tempo.
- As tentativas ficam na partição do pagamento, para que uma só consulta traga tudo. O id é fixo (`att_<pagamento>_<n>`) e serve de `Idempotency-Key` no Atlas e de `orderid` no Boreal.
- O id do estorno contém o id do pagamento. Por isso `GET /v1/refunds/{id}` lê direto pela chave, sem índice.
- `RefundCommitted` soma o já estornado e os estornos pendentes. `PARTIALLY_REFUNDED` e `REFUNDED` não são gravados: saem de `RefundedAmount` na leitura, para nunca se contradizerem.
- O escopo (`payment`, `refund` ou `subscription`) permite usar a mesma chave em operações diferentes, como um pagamento e um estorno.
- `RequestHash` é o SHA-256 dos campos já decodificados: espaços e ordem do JSON não mudam o pedido.
- As chaves de idempotência não expiram. A tabela cresce, mas uma repetição tardia nunca vira nova cobrança.

### Índice `due-index`

| Chave | Valor |
| --- | --- |
| `DuePK` | `DUE#<0 a 7>`, calculado do id do pagamento, do estorno ou da assinatura |
| `DueSK` | quando ele deve voltar para a fila: 30 segundos após a criação, no fim da posse de um worker ou na próxima consulta de um resultado desconhecido. Na assinatura, o próximo vencimento ou a conferência de uma cobrança aberta |

O índice permite achar, sem `Scan`, os pagamentos e estornos gravados que não chegaram à fila. Ele é esparso: só contém itens com `DuePK` e `DueSK`. As 8 partições evitam concentrar todas as criações em uma só, e em troca a busca precisa de 8 consultas. Ele projeta apenas as chaves. A cada 10 segundos, o sweeper consulta o índice, adia `DueSK` em 2 minutos e republica na fila.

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

### Escrita condicional e transação

O `POST /v1/payments` usa `TransactWriteItems` para gravar a chave de idempotência e o pagamento, os dois com `attribute_not_exists(PK)`.

- **Por que transação:** uma chave sem pagamento prenderia o cliente, e um pagamento sem chave permitiria criar outro.
- **Por que condição:** entre chamadas simultâneas com a mesma chave, só uma grava. As outras leem o registro vencedor: com o mesmo hash, recebem o mesmo pagamento, no estado atual; com outro, `409`.
- **Conflito entre transações:** é repetido até 10 vezes, com espera crescente.

A republicação usa `UpdateItem` para adiar `DueSK`, só se ele ainda tiver o valor lido no índice. Assim, entre várias réplicas, só uma republica. O adiamento vem antes da publicação: se o processo morrer entre os dois, o pagamento vence de novo.

O worker faz três escritas por cobrança:

1. **Posse:** `UpdateItem` grava `LeaseToken` e `LeaseUntil` (40 segundos), só se o pagamento estiver pendente e sem dono. Evita trabalho repetido.
2. **Tentativa:** uma transação a grava como `SENDING` antes de chamar o gateway, só se a posse ainda for do worker. Se ele morrer depois disso, o próximo consulta o gateway antes de cobrar. Ao trocar de gateway, a mesma transação grava o resultado do anterior.
3. **Resultado:** uma transação atualiza pagamento e tentativa juntos, também só com a posse. No estado final, remove `DuePK` e `DueSK`, e o pagamento sai do índice.

Antes de reenviar uma cobrança sem resposta, uma transação grava `SentAt`. Se o reenvio for recusado como "não processado", o pagamento continua `UNKNOWN` até passarem 2 minutos entre um envio e o seguinte, porque o envio anterior ainda pode virar cobrança. O prazo é uma suposição: o contrato do gateway não informa esse limite.

A exceção é a cobrança que o gateway já aceitou, ou de que há indício (`Accepted`), como uma resposta de sucesso ilegível: um "não processado" nunca a encerra, por mais tempo que passe. Em troca, ela pode ficar em `UNKNOWN` sem fim se o gateway deixar de reconhecê-la, e alguém precisará investigar.

A posse sozinha não impede a cobrança dupla, porque pode vencer com um worker congelado. Quem impede é a tentativa gravada antes de cada chamada: no Atlas, o id fixo é cobrado uma única vez; no Boreal, vale a regra dos 2 minutos.

O estorno mantém uma conta sempre verdadeira, `RefundCommitted` = estornado + pendente, com uma transação por passo:

1. **Pedido:** grava a chave, o estorno e a reserva, só se `RefundCommitted` não passar do valor capturado. Entre pedidos simultâneos, o DynamoDB recusa o que excede.
2. **Envio:** grava `SentAt` e `KnownNotices` antes de chamar o gateway, só com a posse.
3. **Confirmação:** grava `PROV#<id no gateway>` com `attribute_not_exists`, soma `RefundedAmount` e, se for a resposta do gateway, conclui o estorno. Se o aviso já tinha contado o valor, só conclui e devolve a reserva. É essa condição que faz a resposta e os webhooks repetidos contarem uma vez.
4. **Recusa:** grava `FAILED` e devolve a reserva, só com a posse.

O webhook de cobrança aprovada grava `CAPTURED`, o resultado da tentativa e a retirada da posse em uma transação, só se o pagamento ainda não estiver capturado. O worker que perdeu a posse não consegue mais gravar nada nele. Se o pagamento for de uma assinatura, a transação também põe a assinatura no `due-index` e muda a `Version` dela.

A assinatura não usa posse. Cada passo regrava o item só se `Version` ainda for a lida, e quem perde lê de novo:

1. **Abrir a cobrança:** uma transação grava a assinatura, a cobrança e o pagamento, só se os pagamentos anteriores do ciclo continuarem `DECLINED`. Nunca há cobrança sem pagamento, nem o contrário.
2. **Reagir ao resultado:** marca o próximo ciclo, a próxima tentativa ou `PAST_DUE`.

### Onde a leitura pode estar desatualizada

Só no `due-index`, que é um índice global e não aceita leitura forte. Por isso ele só aponta candidatos, e a escrita condicional na tabela confirma cada um.

## Logs

São em JSON, na saída padrão e, se `LOG_FILE` estiver definida, também em um arquivo. No compose, ficam em `tmp/api.log` e `tmp/worker.log`, na raiz do repositório, e continuam lá quando os contêineres são recriados. Para seguir um pagamento ou uma assinatura, filtre pelo final do id, que também aparece no id do que nasceu dele. O rastro começa na API, com `pagamento criado` ou, na assinatura, `assinatura criada`.

```bash
grep -h <id sem o prefixo pay_> tmp/*.log
```

Os arquivos só crescem: não há rotação. Para esvaziar um deles, use `: > tmp/api.log`, sem parar o serviço. Se o arquivo não abrir, o serviço sobe assim mesmo e avisa na saída padrão.

O `cardToken`, o `customerRef`, as chaves e os segredos não são gravados. Quatro erros pedem ação de uma pessoa:

| Mensagem | O que fazer |
| --- | --- |
| `cobrança em dobro` | Estornar no painel a cobrança que não vale para o pagamento |
| `estorno do gateway atribuído a dois pedidos` | Conferir no painel se os dois estornos iguais do pagamento saíram, e fazer o que faltar |
| `estorno sem confirmação` | Conferir no painel se o estorno saiu. Se não saiu, fazer por lá |
| `cobrança de assinatura aprovada depois de recusada` | Conferir se o ciclo foi pago duas vezes. Se foi, estornar uma |

## Limitações conhecidas

- **Webhook perdido:** se a API ficar fora até o gateway desistir de avisar, um estorno feito no painel não entra no saldo. O gateway ainda recusa o que passar do valor, e o nosso estorno termina em `FAILED`.
- **Estorno do Boreal sem resposta e sem webhook:** depende de conferência manual.
- **Relógios dos workers:** com mais de cerca de 30 s de diferença entre dois workers, um estorno do Boreal sem resposta pode ficar com o aviso de outro igual ainda em andamento e aparecer como `SUCCEEDED` sem ter saído.
- **Muitas assinaturas vencendo juntas:** elas dividem o índice com os pagamentos parados, e cada varredura de um worker traz até 100 itens por partição, cerca de 80 por segundo. Um pico maior atrasa os dois.
- **Sucesso cortado do Boreal:** se a aprovação chegar pela metade e a consulta negar a cobrança por mais de 2 minutos, o worker reenvia. Isso exige que o Boreal descumpra o contrato. No Atlas há proteção.
