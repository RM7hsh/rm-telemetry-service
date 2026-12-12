# `rm-telemetry-service` — Layer 3 (Go Microservice & GitOps Chart)

Продуктовый Go-микросервис приёма и выдачи телематических событий с полной телеметрией и автоматическим деплоем через Helm + ArgoCD.

## Возможности сервиса (`cmd/server/main.go`)
- `GET /healthz`, `GET /readyz` — пробы готовности (проверка соединений к **PostgreSQL CloudNativePG** и **Valkey**).
- `POST /api/v1/events` — валидация JSON (`device_id`, `event_type`, `payload`), запись в PostgreSQL, обновление счётчика Prometheus и инвалидация кэша Valkey.
- `GET /api/v1/events` — чтение последних событий с кэшированием в Valkey.
- `GET /metrics` — Prometheus-метрики (`telemetry_events_ingested_total`, `telemetry_http_requests_total`, `http_request_duration_seconds`).
- **Observability:** структурированные JSON-логи в `stdout` (с `trace_id`) + экспорт спанов OpenTelemetry HTTP (`OTEL_EXPORTER_OTLP_ENDPOINT` -> `otel-collector-opentelemetry-collector.observability.svc.cluster.local:4318` -> Grafana Tempo).

## Локальная проверка и сборка

```bash
# Юнит-тесты с race detector
go test -count=1 -race -v ./...

# Сборка контейнера (мультистейдж golang:1.25-alpine -> distroless nonroot)
docker build -t git.lab.rm.se/rm-cloud/rm-telemetry-service:0.1.0 .
```

- Helm-чарт находится в `charts/telemetry-api/` (`HTTPRoute` для `https://api.lab.rm.se`, `ServiceMonitor` / Prometheus scrape annotations).
- CI/CD пайплайн описан в `.gitea/workflows/ci-cd.yaml` (ориентирован на раннер с Node.js + Kaniko/Trivy/Cosign; в изолированной лабе без доступа к `nodejs.org` сборка выполняется локальным Docker CLI с пушем в Gitea OCI Registry).
