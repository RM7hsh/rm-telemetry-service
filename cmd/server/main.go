package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	"go.opentelemetry.io/otel/trace"
)

type TelemetryEvent struct {
	ID        int64     `json:"id,omitempty"`
	DeviceID  string    `json:"device_id"`
	EventType string    `json:"event_type"`
	Payload   string    `json:"payload"`
	CreatedAt time.Time `json:"created_at,omitempty"`
}

var (
	httpRequestsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "telemetry_http_requests_total",
			Help: "Total HTTP requests processed by rm-telemetry-service.",
		},
		[]string{"method", "path", "status"},
	)
	httpRequestDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "telemetry_http_request_duration_seconds",
			Help:    "HTTP request latency histogram.",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"method", "path"},
	)
	eventsIngestedTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "telemetry_events_ingested_total",
			Help: "Total telemetry events persisted.",
		},
	)
)

func init() {
	prometheus.MustRegister(httpRequestsTotal, httpRequestDuration, eventsIngestedTotal)
}

func initTracer(ctx context.Context, logger *slog.Logger) func(context.Context) error {
	endpoint := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")
	if endpoint == "" {
		return func(context.Context) error { return nil }
	}
	exporter, err := otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(endpoint))
	if err != nil {
		logger.Warn("otel exporter init failed, continuing without tracing", "err", err)
		return func(context.Context) error { return nil }
	}
	res, _ := resource.Merge(
		resource.Default(),
		resource.NewWithAttributes(semconv.SchemaURL, semconv.ServiceName("rm-telemetry-service")),
	)
	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exporter), sdktrace.WithResource(res))
	otel.SetTracerProvider(tp)
	return tp.Shutdown
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func newRouter(logger *slog.Logger, db *pgxpool.Pool, rdb *redis.Client) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if db != nil {
			if err := db.Ping(r.Context()); err != nil {
				http.Error(w, `{"status":"db_unavailable"}`, http.StatusServiceUnavailable)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ready"}`))
	})
	mux.Handle("/metrics", promhttp.Handler())

	mux.HandleFunc("/api/v1/events", func(w http.ResponseWriter, r *http.Request) {
		span := trace.SpanFromContext(r.Context())
		traceID := span.SpanContext().TraceID().String()
		w.Header().Set("Content-Type", "application/json")

		switch r.Method {
		case http.MethodPost:
			var ev TelemetryEvent
			if err := json.NewDecoder(r.Body).Decode(&ev); err != nil || ev.DeviceID == "" {
				http.Error(w, `{"error":"invalid payload"}`, http.StatusBadRequest)
				return
			}
			ev.CreatedAt = time.Now().UTC()
			if db != nil {
				err := db.QueryRow(r.Context(),
					`INSERT INTO telemetry_events (device_id, event_type, payload) VALUES ($1, $2, $3) RETURNING id, created_at`,
					ev.DeviceID, ev.EventType, ev.Payload,
				).Scan(&ev.ID, &ev.CreatedAt)
				if err != nil {
					logger.Error("db insert failed", "err", err, "trace_id", traceID)
					http.Error(w, `{"error":"persistence failed"}`, http.StatusInternalServerError)
					return
				}
			}
			if rdb != nil {
				if raw, err := json.Marshal(ev); err == nil {
					_ = rdb.Set(r.Context(), "last_event:"+ev.DeviceID, raw, 5*time.Minute).Err()
				}
			}
			eventsIngestedTotal.Inc()
			logger.Info("event ingested", "device_id", ev.DeviceID, "event_type", ev.EventType, "trace_id", traceID)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(ev)

		case http.MethodGet:
			if db == nil {
				_ = json.NewEncoder(w).Encode([]TelemetryEvent{})
				return
			}
			rows, err := db.Query(r.Context(),
				`SELECT id, device_id, event_type, payload, created_at FROM telemetry_events ORDER BY id DESC LIMIT 50`)
			if err != nil {
				logger.Error("db query failed", "err", err, "trace_id", traceID)
				http.Error(w, `{"error":"query failed"}`, http.StatusInternalServerError)
				return
			}
			defer rows.Close()
			events := make([]TelemetryEvent, 0, 50)
			for rows.Next() {
				var ev TelemetryEvent
				if err := rows.Scan(&ev.ID, &ev.DeviceID, &ev.EventType, &ev.Payload, &ev.CreatedAt); err == nil {
					events = append(events, ev)
				}
			}
			_ = json.NewEncoder(w).Encode(events)

		default:
			http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		}
	})

	return otelhttp.NewHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		mux.ServeHTTP(rec, r)
		httpRequestsTotal.WithLabelValues(r.Method, r.URL.Path, strconv.Itoa(rec.status)).Inc()
		httpRequestDuration.WithLabelValues(r.Method, r.URL.Path).Observe(time.Since(start).Seconds())
	}), "http-server")
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	shutdownTracer := initTracer(ctx, logger)
	defer func() { _ = shutdownTracer(context.Background()) }()

	var db *pgxpool.Pool
	if dsn := os.Getenv("DATABASE_URL"); dsn != "" {
		pool, err := pgxpool.New(ctx, dsn)
		if err != nil {
			logger.Error("postgres connect failed", "err", err)
			os.Exit(1)
		}
		defer pool.Close()
		_, err = pool.Exec(ctx, `
			CREATE TABLE IF NOT EXISTS telemetry_events (
				id BIGSERIAL PRIMARY KEY,
				device_id TEXT NOT NULL,
				event_type TEXT NOT NULL,
				payload TEXT NOT NULL,
				created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
			);`)
		if err != nil {
			logger.Error("schema migration failed", "err", err)
			os.Exit(1)
		}
		db = pool
	}

	var rdb *redis.Client
	if redisAddr := os.Getenv("REDIS_ADDR"); redisAddr != "" {
		rdb = redis.NewClient(&redis.Options{Addr: redisAddr})
		defer func() { _ = rdb.Close() }()
	}

	instrumented := newRouter(logger, db, rdb)

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           instrumented,
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		logger.Info("rm-telemetry-service starting", "port", port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("server error", "err", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down gracefully")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}
