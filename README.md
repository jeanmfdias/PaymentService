Arquivo do [Desafio](DESAFIO.md)

- Parte 1: Branch `feat/stage-1`
- Parte 2: Branch `feat/stage-1-stage-2`
- Parte 3: Branch `feat/stage-1-stage-2-stage-3`
- Parte 4: Branch `feat/stage-1-stage-2-stage-3-stage-4`
- Parte 5: Branch `fix/stage-5`
- Parte 6: Branch `release`

[Decisões](DECISOES.md) a respeito da Parte 1 à 4

[Análise](legado/ANALISE.md) da Parte 5

## Como executar

`docker compose up --build`

Rodar os testes `docker compose run --rm --build testes`

## CI

| Etapa | Comando |
| --- | --- |
| Lint | `docker compose run --rm lint` |
| Testes da API, com `-race`, LocalStack e simulador | `docker compose run --rm --build testes` |
| Testes de legado/ e simulador/, com -race | `docker compose run --rm testes-raiz` |

