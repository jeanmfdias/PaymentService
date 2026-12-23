# Regras

- Siga as definições da Parte 1 do [README.md](README.md)
- Utilize sempre via docker
- Crie o projeto dentro de `./api`
- Para toda implementação de feature nova, deverá nascer com seu respectivo teste unitário/feature
- Para todo o bug deve ser adicionado um teste com o cenário identificado resultando em falha e após a correção o teste deverá passar automaticamente

## Arquitetura

- Mantenha sempre as struct separadas por dominio
- Toda a regra de negócio deverá estar em um arquivo separado do entrypoint com as rotas
- A criação do worker deve respeitar o mesmo principio, regras de negócio separado do core de processamento
- Queue do SQS deve obrigatóriamente estar configurado como FIFO

## Stack

- Golang 1.24
- DynamoDB utilizando o localstack Docker
- SQS utilizando via localstack Docker

## Agents

- Carregar especificações do arquivo `AGENTS.md`