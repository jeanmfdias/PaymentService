## AI

Utilizei o CLAUDE para analisar e documentar o comportamento e fluxo atual do Worker, e montar os cenários de testes para as correções.

## Itens Corrigidos

Ambas as correções resolvem o problema de estornos que não aconteceram para os clientes, mas em nosso sistema mostra que ocorreu.

1. Era devido a função de refund apenas tratar o response 2 do boreal, e no simulador/README.md indicar que o response 3 é de falha também, com isso no worker o response 3 por não estar sendo tratado, seguia como sucesso.

- Para corrigir travei para apenas retornar sucesso quando o código de response for 1, e para demais casos retornar como erro. Response 2 ou 3 tem tratamentos específicos e caso apareça um novo retorna como erro direto.

2. Na função settledAttempt não é verificado o tipo (Kind) da tentativa validando apenas se é uma tentativa capturada, dessa forma caso a última tentativa capturada for um Refund ele irá tentar fazer o Refund de Refund.

- Para corrigir adicionei o check no Kind != "SALE" para ele ignorar

## Itens identificados para correção

Estão ordenados da maior prioridade para a mais baixa

1. Estornando até 5x caso a resposta se perca pois o Boreal não tem idempotência. Correção deve validar o total já estornado antes de tentar um novo estorno
2. Risco de pedidos perdidos pois o além worker excluir a mensagem da queue sem verificar se houve algum retorno válido, marca o pedido como processado
3. Log salvando até dados sensíveis, remover principalmente o `security_key` e atualizar no a chave no Boreal
4. Centavos perdidos devido a parse do int64 do float64 remover as casas. Correção trocar para `math.Round`
5. SavePayment salva sem verificação, caso dois processos estejam manipulando o mesmo pagamento um pode sobrescrever o que o outro salvou. Correção adicionar um campo para indicar se houve atualização marcando como versão
6. Tratar a fila travada devido ao Sleep de 60s além de retentar 5x, caso instabilidade no gateway. Ideal é adicionar um timeout menor, ao invés de ficar esperando. Pois com o sleep se o gateway cair por 1 hora, apenas será processado 12 pagamentos no worker, caindo no problema do item 2

## Clientes afetados

1. Estorno falso: Pagamentos REFUND e CAPTURED com ProviderReference em branco
2. Pedidos Perdidos: Em casos do worker cair antes de finalizar, o pedido é marcado como processado antes de efetuar o reembolso, para identificar teria que cruzar por pagamento e valor
3. Centavos a menos: comparar o valor dos pedidos com o total estornado pelo gateway

Para corrigir:

1. Após identificar os pedidos afetados
2. Validar no gateway o real valor estornado, identificar quanto que falta
3. Marcar tentativas falsas com FAILED e atualizar o valor de Refunded com gateway, para evitar o worker recusar por falta de saldo
4. Enviar com um ID novo o estorno apenas com a diferença que falta, e em caso de qualquer falha, antes de reenviar, consultar no gateway