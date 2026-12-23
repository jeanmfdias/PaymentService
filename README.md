# Desafio técnico: orquestrador de pagamentos

Você vai construir um serviço pequeno em Go que cobra cartões em dois gateways, sobrevive às falhas deles e nunca cobra o cliente duas vezes. Também vai investigar um worker com defeito.

O domínio é fictício. O código que você entregar não será usado por nós.

## Regras do jogo

- **Prioridade:** uma parte menor, correta e testada vale mais do que tudo pela metade. A ordem das partes é a ordem de importância, com uma exceção: não deixe a parte 5 de fora. Se algo não for feito, escreva o que faltou.
- **Stack:** Go, DynamoDB e SQS são obrigatórios. Os dois rodam no LocalStack, já no `compose.yaml`, e não é preciso conta na AWS. Todo o estado do serviço fica no DynamoDB. Bibliotecas são livres, desde que você saiba explicar por que cada uma está ali.
- **IA:** pode usar. Conte no README onde usou e entregue só o que você entende e sabe explicar.
- **Dúvidas:** pergunte. Se não der para esperar a resposta, decida, siga e registre a decisão.

| Parte | O que é |
| --- | --- |
| 1 | API de pagamento, persistência e fila |
| 2 | Gateways, cascata e resposta que não voltou |
| 3 | Webhooks e estorno |
| 4 | Assinatura |
| 5 | Investigação do worker legado |
| 6 | Operação e documentação |

## O que já vem pronto

```bash
docker compose up --build
```

- `localhost:4566`: DynamoDB e SQS. Crie a tabela e as filas do jeito que o seu desenho pedir.
- `localhost:9090`: simulador dos gateways Atlas e Boreal. O contrato, os cartões de teste e as chaves estão em [simulador/README.md](simulador/README.md). Não altere o simulador.
- `legado/`: o worker da parte 5.

Seu serviço responde em `localhost:8080`.

## Parte 1: API de pagamento, persistência e fila

`POST /v1/payments`, com o cabeçalho `Idempotency-Key` obrigatório:

```json
{ "amount": 1050, "currency": "USD", "cardToken": "tok_ok", "customerRef": "cli_123" }
```

`amount` é em centavos. A resposta é `202`, antes de falar com o gateway:

```json
{ "id": "pay_...", "status": "PROCESSING" }
```

`GET /v1/payments/{id}`:

```json
{
  "id": "pay_...",
  "status": "CAPTURED",
  "amount": 1050,
  "currency": "USD",
  "refundedAmount": 0,
  "attempts": [
    { "id": "att_...", "gateway": "atlas", "status": "DECLINED", "declineCode": "do_not_honor", "providerReference": "at_000001" },
    { "id": "att_...", "gateway": "boreal", "status": "CAPTURED", "declineCode": null, "providerReference": "bo_000002" }
  ]
}
```

Status do pagamento: `PROCESSING`, `CAPTURED`, `DECLINED`, `UNKNOWN`, `PARTIALLY_REFUNDED`, `REFUNDED`.

Requisitos:

1. A mesma `Idempotency-Key` com o mesmo corpo devolve o mesmo pagamento, inclusive com chamadas simultâneas. Com outro corpo, devolve `409`.
2. A cobrança acontece em um worker que consome a SQS.
3. Se o processo morrer em qualquer ponto entre gravar o pagamento e publicar na fila, o pagamento não pode ficar esquecido.
4. A mesma mensagem pode chegar duas vezes, ou a dois workers ao mesmo tempo. O cliente é cobrado uma vez.
5. Um pagamento lento não pode segurar os outros.
6. As garantias de unicidade e de saldo vêm do DynamoDB (escrita condicional ou transação), não de trava em memória. Nenhuma consulta do serviço usa `Scan`.

## Parte 2: gateways, cascata e resposta que não voltou

Tente primeiro o Atlas e depois o Boreal, seguindo esta regra:

| O que aconteceu | O que fazer |
| --- | --- |
| Aprovado | `CAPTURED`. |
| Saldo insuficiente ou cartão roubado | `DECLINED`. Não tenta o outro gateway. |
| "Do not honor" | Tenta o outro gateway. Se não houver outro, `DECLINED`. |
| O gateway garante que não processou | Tenta o outro gateway. |
| Não dá para saber se cobrou | `UNKNOWN`. Descubra a verdade antes de qualquer nova cobrança. |

O timeout das suas chamadas aos gateways deve ser de no máximo 5 segundos. Um pagamento `UNKNOWN` precisa se resolver sozinho.

A ordem dos gateways e as regras devem ser fáceis de mudar, e um terceiro gateway deve entrar sem mexer na lógica de cascata.

## Parte 3: webhooks e estorno

`POST /webhooks/atlas` e `POST /webhooks/boreal` recebem os avisos dos gateways:

1. Recuse assinatura inválida.
2. O mesmo evento chega mais de uma vez. O efeito é um só.
3. O webhook pode chegar antes da resposta HTTP da própria cobrança.
4. Alguém pode estornar direto no painel do gateway. O seu saldo precisa refletir isso.

`POST /v1/payments/{id}/refunds`, com `Idempotency-Key` e corpo `{ "amount": 500 }`, responde `202` com `{ "id": "ref_...", "status": "PROCESSING" }`. Aceita estornos parciais. A soma nunca passa do valor capturado, mesmo com pedidos simultâneos.

`GET /v1/refunds/{id}` mostra o resultado: `PROCESSING`, `SUCCEEDED` ou `FAILED`.

## Parte 4: assinatura

`POST /v1/subscriptions`, com `Idempotency-Key`, recebe `{ "amount", "currency", "cardToken", "customerRef", "intervalDays" }` e responde `201`. A primeira cobrança vence na criação.

`GET /v1/subscriptions/{id}` mostra `status` (`ACTIVE` ou `PAST_DUE`), `nextChargeAt` e os ids dos pagamentos.

- **Aprovado:** o próximo ciclo conta do vencimento, não da hora em que a cobrança rodou.
- **Saldo insuficiente ou "do not honor":** tenta de novo 24, 48 e 72 horas depois da primeira recusa. Se todas falharem, `PAST_DUE`.
- **Cartão roubado:** `PAST_DUE` na hora, sem nova tentativa.
- Dois workers rodando juntos nunca cobram o mesmo ciclo duas vezes.

Para testar sem esperar, exponha `POST /internal/run-renewals` com `{ "now": "2027-01-15T12:00:00Z" }`, que processa tudo o que venceu até essa data. A rota só pode existir quando uma variável de ambiente a ligar.

## Parte 5: investigação do worker legado

Leia [legado/INCIDENTE.md](legado/INCIDENTE.md) e `legado/estorno.go`. Entregue:

1. `legado/ANALISE.md`, com até duas páginas: a causa do incidente, os outros defeitos que encontrou em ordem de gravidade (com o efeito de cada um), como achar os clientes afetados e como corrigir a situação deles sem estornar em dobro.
2. A correção dos **dois** defeitos que você considera mais graves, cada uma com um teste que falha antes e passa depois. Não reescreva o worker.

## Parte 6: operação e documentação

1. Logs estruturados que permitam seguir um pagamento da API até o gateway. Nada sensível nos logs.
2. Encerramento limpo: um deploy no meio de uma cobrança não perde nem duplica trabalho.
3. Um comando que sobe tudo e um comando que roda os testes. Pipeline de CI com lint e testes com `-race`.
4. `DECISOES.md`, com até duas páginas:
   - o modelo no DynamoDB: chaves, índices, as consultas que cada um atende, onde usou escrita condicional ou transação e por quê, e onde a leitura pode estar desatualizada;
   - as três decisões mais importantes, com o que você abriu mão em cada uma;
   - as métricas e os alertas que criaria no primeiro dia, e o que faria ao receber cada alerta;
   - o que quebra primeiro com 100 vezes mais volume e como resolveria;
   - o que ficou de fora e o que faria em seguida.

## Testes

Teste o que dá prejuízo se falhar: idempotência, concorrência, timeout, webhook repetido e saldo de estorno. Os testes de concorrência devem rodar contra o DynamoDB do LocalStack, não contra um repositório em memória. Não medimos cobertura.

## O que não fazer

Tela, login, cadastro de lojista, webhook de saída, 3DS, imposto, Terraform ou deploy na nuvem. Não vale ponto extra.

## Entrega

Um repositório Git privado, com o histórico de commits (não junte tudo em um só), e um README com os comandos e onde usou IA.

## O que avaliamos

| Peso | Critério |
| --- | --- |
| 30% | Correção com dinheiro: não cobra nem estorna em dobro, não perde pagamento |
| 20% | Tratamento de falhas dos gateways |
| 15% | Modelagem de dados e concorrência |
| 15% | Investigação do legado |
| 10% | Clareza do código e dos testes |
| 10% | Operação, documentação e decisões |
