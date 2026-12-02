# MBA — Desafio de Arquitetura: Cotação de Seguros

PoC em Go para aumentar a resiliência da `quotation-api` por meio de timeout, circuit breaker, cache Redis e fallback parcial.

## Pré-requisitos

- Go 1.25
- Docker e Docker Compose v2
- GNU Make

## Como subir o ambiente

Na raiz do projeto, execute:

```bash
make up
```

Para verificar os serviços:

```bash
make ps
```

## Teste de carga

Com o ambiente em execução:

```bash
make load
```

## Testes automatizados

```bash
make test
```

## Evidências

Os prints, os exports do Jaeger e os relatórios estão em [`docs/evidencias/`](docs/evidencias/). Cada evidência é explicada no SAD:

- [Antes da intervenção (linha de base)](docs/sad.md#31-linha-de-base-medida)
- [Depois da intervenção](docs/sad.md#34-resultados-após-a-intervenção)
- [Estado do circuit breaker no tempo](docs/sad.md#estado-do-circuit-breaker-no-tempo-prometheus)
- [Resultados com a paralelização ligada](docs/sad.md#a2-resultados-com-a-paralelização-ligada)

## O que foi implementado

- **Timeout por chamada:** 2 s por parceira, em `http.Client{Timeout}` ([`internal/partner/client.go`](internal/partner/client.go)). O estouro conta como falha para o breaker.
- **Circuit breaker por parceira:** `sony/gobreaker/v2`, com janela deslizante de 30 s em buckets de 3 s. Abre com pelo menos 5 falhas que somem 50% das chamadas, fica 30 s aberto e fecha após 3 sondas com sucesso no meio-aberto ([`internal/partner/protected.go`](internal/partner/protected.go)).
- **Cache Redis por parceira:** TTL de 1 h, com a corretora (`X-Tenant-Id`) na chave para isolar os dados entre corretoras ([`internal/quotation/cache.go`](internal/quotation/cache.go) e [`internal/quotation/redis_store.go`](internal/quotation/redis_store.go)).
- **Fallback parcial:** Quando uma parceira falha, estoura o timeout ou é rejeitada pelo breaker sem entrada válida no cache, a API responde HTTP 200 com `degraded: true` e a parceira em `missing`. Sem nenhuma proposta, responde HTTP 503 com `no quotes available` ([`internal/quotation/service.go`](internal/quotation/service.go)).
- **Consulta paralela às parceiras:** Uma goroutine por parceira, sincronizadas por `sync.WaitGroup`, atrás da flag `PARALLEL_QUOTES`. A flag vem desligada por padrão, e o log de partida mostra `parallel quotes=false`. Para ligar: `PARALLEL_QUOTES=true make reproduce`. Os resultados da seção 3.4 do SAD foram medidos em série.
- **Eventos de trace:** `cache_hit` quando a proposta vem do cache e `circuit_breaker_rejected` quando o breaker rejeita a chamada, sem CPF, placa ou `quote_id`.

## O que ficou como proposta

Está descrito no [SAD](docs/sad.md), sem implementação:

- **Padrões de resiliência:** Retry com backoff, bulkhead, rate limiting e fila ([seção 1.2](docs/sad.md#12-escopo)).
- **Limites conhecidos** ([seção 4.3](docs/sad.md#43-limites-conhecidos)):
  - L-01: Sem limite de chamadas simultâneas por parceira.
  - L-02: Breaker na memória do processo, que não é compartilhado entre réplicas.
  - L-03: Cache invalidado só por TTL.
  - L-04: Sem rate limiting por corretora.
- **Auditoria:** Registro retido por cinco anos e sem regravação (RF-06). Não é persistido na PoC.
- **Operação:** Os alertas A-01 a A-03 e o runbook ([seção 6](docs/sad.md#6-operação-e-gestão-de-mudanças)) estão definidos, mas não há regras configuradas no Prometheus.
- **Implantação e recuperação:** Hospedagem com região primária no Brasil e secundária na União Europeia, RTO e RPO ([seções 5.2](docs/sad.md#52-modelo-de-implantação) e [7](docs/sad.md#7-recuperação-de-desastres)).

## Métricas criadas

| Métrica OTel                  | Nome no Prometheus                 | Atributos             | Onde nasce                                                               |
| ----------------------------- | ---------------------------------- | --------------------- | ------------------------------------------------------------------------ |
| `circuit_breaker.transitions` | `circuit_breaker_transitions_total` | `partner`, `from`, `to` | [`internal/partner/protected.go`](internal/partner/protected.go)       |
| `cache.hits`                  | `cache_hits_total`                 | `tenant_id`, `partner` | [`internal/quotation/cache.go`](internal/quotation/cache.go)            |
| `cache.misses`                | `cache_misses_total`               | `tenant_id`, `partner` | [`internal/quotation/cache.go`](internal/quotation/cache.go)            |

Os valores de `from` e `to` são `closed`, `open` e `half-open`. A latência por parceira não é métrica nova: reaproveita `http_client_request_duration_seconds` (atributo `server_address`), emitida pelo `otelhttp`.

Estado do breaker no tempo, com 1 para aberto e 0 para fechado ou meio-aberto:

```promql
sum by (partner) (circuit_breaker_transitions_total{to="open"})
-
(
  sum by (partner) (circuit_breaker_transitions_total{from="open"})
  or on (partner)
  sum by (partner) (circuit_breaker_transitions_total{to="open"}) * 0
)
```

Print: [`docs/evidencias/depois-breaker-estado.png`](docs/evidencias/depois-breaker-estado.png). A leitura do gráfico e a recuperação simulada estão no [SAD](docs/sad.md#estado-do-circuit-breaker-no-tempo-prometheus).

Taxa de acerto do cache:

```promql
sum(cache_hits_total) / (sum(cache_hits_total) + sum(cache_misses_total))
```

## O que faria diferente com mais tempo

- **Gauge de estado do breaker:** Exporia o estado atual como gauge por parceira, em vez de derivá-lo da diferença entre contadores. A consulta ficaria trivial, haveria 0 antes da primeira abertura e o estado não dependeria do processo ter visto todas as transições.
- **Bulkhead por parceira:** Limitaria as chamadas simultâneas por parceira (L-01). Isso é ainda mais necessário com `PARALLEL_QUOTES=true`, que concentra a carga sobre a `partner-degrading`.
- **Breaker compartilhado via Redis:** Guardaria o estado do breaker no Redis para que todas as réplicas vejam o mesmo circuito (L-02).
- **Retry com backoff e jitter:** Repetiria só falhas transitórias, como o 503, dentro do orçamento de tempo da cotação e com cuidado com o custo de R$ 0,04 por consulta.
- **Rate limit por corretora:** Impediria que uma corretora consuma a capacidade das demais (L-04).
- **Alertas no Alertmanager:** Transformaria A-01 a A-03 em regras do Prometheus com roteamento real, em vez de deixá-los só no documento.
- **Teste de carga no CI:** Rodaria o `make reproduce` no pipeline e falharia o build se o sucesso ficasse abaixo de 95% (RNF-01) ou o p95 acima de 2,5 s (RNF-04).
- **Persistência da auditoria:** Gravaria o registro de cada cotação apresentada em armazenamento imutável, como o S3 Object Lock proposto na seção 5.2, para cumprir o RF-06.

## Documentação

- [Enunciado do desafio](docs/enunciado.md)
- [System Architecture Document (SAD)](docs/sad.md)
