package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/signal"
	"reflect"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/common/model"
	"github.com/sirupsen/logrus"
	"github.com/spf13/viper"
)

// RunMCPServer starts an MCP stdio server using the official go-sdk.
func RunMCPServer() error {
	impl := &mcp.Implementation{Name: "housekeeper-clickhouse-mcp", Title: "Housekeeper ClickHouse", Version: "0.3.0"}
	srv := mcp.NewServer(impl, &mcp.ServerOptions{})

	// Initialize Prometheus client
	if err := initPrometheus(); err != nil {
		return fmt.Errorf("failed to initialize prometheus client: %v", err)
	}

	// Build description with allowed databases. Kept deliberately compact:
	// several MCP clients truncate tool descriptions around ~2k chars, so base
	// mechanics come first, then role caveats (query_extra_description), then
	// deployment guidance (extra_tool_description) in decreasing order of
	// importance to a client-side agent.
	allowedDbs := getAllowedDatabases()
	dbList := strings.Join(allowedDbs, ", ")
	toolDesc := fmt.Sprintf(`Read-only queries against ClickHouse databases (%s).

Modes: structured (table, columns, where, order_by, limit; system.* is auto-wrapped in clusterAllReplicas for cluster-wide reads) or free-form sql (single SELECT/WITH; use for joins, aggregations, CTEs).
Validator: only db.table and clusterAllReplicas('cluster', db.table) table refs are accepted; cluster(), remote(), writes and DDL are blocked. Columns may be REVOKED per deployment — attribute queries via normalized_query_hash + log_comment/lc_* metadata rather than raw text.
system.* tables are per-node (wrap them yourself in sql mode); replicated tables: read directly; sharded tables: clusterAllReplicas. Cluster names: system.clusters. Query-log/history reads: ALWAYS include an event_date filter (partition pruning) alongside event_time.`, dbList)

	// clickhouse_query-only guidance (restricted-route caveats); not seen by the
	// elevated diagnose agent. Placed BEFORE the shared deployment guidance so
	// truncating clients still see the caveats that change tool behavior.
	if qextra := strings.TrimSpace(viper.GetString("mcp.query_extra_description")); qextra != "" {
		toolDesc = toolDesc + "\n\n" + qextra
	}
	// Shared deployment guidance (also given to the diagnose agent).
	if extra := strings.TrimSpace(viper.GetString("mcp.extra_tool_description")); extra != "" {
		toolDesc = toolDesc + "\n\nDeployment-specific guidance:\n" + extra
	}

	inputSchema, err := queryInputSchema()
	if err != nil {
		return fmt.Errorf("failed to build the clickhouse_query input schema: %v", err)
	}
	mcp.AddTool[queryArgs, map[string]any](
		srv,
		&mcp.Tool{
			Name:        "clickhouse_query",
			Title:       "Query ClickHouse tables",
			Description: toolDesc,
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
			InputSchema: inputSchema,
		},
		func(ctx context.Context, req *mcp.CallToolRequest, qa queryArgs) (*mcp.CallToolResult, map[string]any, error) {
			// Note: OrderBy might be empty, which is valid
			if err := validateQueryArgs(qa); err != nil {
				return nil, nil, err
			}
			ctx, cancel := withToolTimeout(ctx, "clickhouse.query_timeout_seconds")
			defer cancel()
			rows, truncated, err := runClickhouseQuery(ctx, qa)
			if err != nil {
				return nil, nil, err
			}
			data := map[string]any{"results": rows, "count": len(rows), "truncated": truncated}
			// Produce a concise, useful text summary for the LLM/UI
			summary := summarizeRows(rows)
			if truncated {
				summary += fmt.Sprintf("\n(truncated at %d rows; add aggregation, filters or LIMIT)", len(rows))
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: summary}},
			}, data, nil
		},
	)

	defaultPromDesc := `Execute PromQL range queries against Prometheus metrics.

start/end: RFC3339 UTC or relative ("-30m", "-1h"). end defaults to now(), start to 1h before end. Future timestamps are rejected. Prefer relative ("-30m") when the current time isn't known.
step: Go duration ("30s", "1m"). Defaults to the window/50 (at least 15s); at most 11000 points per series. Results are capped at 100 series, 2000 raw samples and about 40 KB (truncated: true when cut) — aggregate high-cardinality queries. Prometheus warnings and info notes (partial data, rate() on a non-counter) follow the values.`
	registerPrometheusTool(srv, "prometheus_query", "Query Prometheus metrics", defaultPromDesc, defaultPromEndpoint)

	// Optional: in-account, Bedrock-backed agentic diagnosis tool. Only exposed
	// when bedrock.region + bedrock.model_id are configured. Runs server-side
	// with the analyst connection and returns only a summary.
	var runner *diagnoseRunner
	if bedrockEnabled() {
		runner = newDiagnoseRunner(viper.GetInt("bedrock.max_concurrent_jobs"), runDiagnosis)
		registerDiagnoseTool(srv, runner)
		registerDiagnoseAsyncTools(srv, runner)
		logrus.Info("diagnose tools enabled (Bedrock in-account analysis, sync + async)")
	}

	return runHTTPMCPServer(srv, runner)
}

// queryInputSchema returns the clickhouse_query input schema, inferred from queryArgs.
func queryInputSchema() (*jsonschema.Schema, error) {
	// jsonschema-go infers ["null", "array"] for a slice. Some tool-calling APIs
	// accept only one type per property, so declare "columns" as a plain array.
	return jsonschema.For[queryArgs](&jsonschema.ForOptions{
		TypeSchemas: map[reflect.Type]*jsonschema.Schema{
			reflect.TypeFor[[]string](): {Type: "array", Items: &jsonschema.Schema{Type: "string"}},
		},
	})
}

func registerPrometheusTool(srv *mcp.Server, name, title, description, endpoint string) {
	mcp.AddTool[prometheusArgs, map[string]any](
		srv,
		&mcp.Tool{
			Name:        name,
			Title:       title,
			Description: description,
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		},
		func(ctx context.Context, req *mcp.CallToolRequest, pa prometheusArgs) (*mcp.CallToolResult, map[string]any, error) {
			if pa.Query == "" {
				return nil, nil, fmt.Errorf("query is required")
			}

			start, end, err := validateAndParseTimeRange(pa.Start, pa.End)
			if err != nil {
				return nil, nil, err
			}

			step, err := resolveStep(pa.Step, start, end)
			if err != nil {
				return nil, nil, err
			}

			ctx, cancel := withToolTimeout(ctx, "prometheus.query_timeout_seconds")
			defer cancel()
			result, notes, err := queryPrometheus(ctx, endpoint, pa.Query, start, end, step)
			if err != nil {
				return nil, nil, err
			}

			data := map[string]any{"result": result}
			if len(notes) > 0 {
				data["notes"] = notes
			}

			var summary string
			if resultMap, ok := result.(map[string]interface{}); ok {
				if lastValues, ok := resultMap["last_values"].([]map[string]interface{}); ok && len(lastValues) > 0 {
					var parts []string
					for _, val := range lastValues {
						metric := val["metric"].(model.Metric)
						value := val["value"].(model.SampleValue)
						parts = append(parts, fmt.Sprintf("%v: %v", metric, value))
					}
					summary = strings.Join(parts, "\n")
					if truncated, _ := resultMap["truncated"].(bool); truncated {
						summary += fmt.Sprintf("\n(%d series in total; %s)", resultMap["series_total"], promTruncatedNotice)
					}
				} else if raw, ok := resultMap["raw_result"]; ok {
					summary = fmt.Sprintf("%v", raw)
				} else {
					summary = "Query returned data in non-matrix format"
				}
			} else {
				summary = fmt.Sprintf("%v", result)
			}
			if len(notes) > 0 {
				summary += "\n" + strings.Join(notes, "\n")
			}

			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: summary}},
			}, data, nil
		},
	)
}

// withToolTimeout bounds a tool call by the timeout in seconds at configKey.
// A value <= 0 leaves ctx unbounded. The ClickHouse driver derives
// max_execution_time (timeout + 5s) from the deadline, so a ClickHouse timeout
// must stay at or below the profile's max_execution_time constraint minus 5.
func withToolTimeout(ctx context.Context, configKey string) (context.Context, context.CancelFunc) {
	if s := viper.GetInt(configKey); s > 0 {
		return context.WithTimeout(ctx, time.Duration(s)*time.Second)
	}
	return context.WithCancel(ctx)
}

func secondsSetting(key string) time.Duration {
	return time.Duration(viper.GetInt(key)) * time.Second
}

// runHTTPMCPServer serves MCP over HTTP until SIGTERM or SIGINT, then shuts
// down gracefully: it stops accepting connections and waits, up to
// http.shutdown_timeout_seconds, for in-flight requests and async diagnoses.
func runHTTPMCPServer(srv *mcp.Server, runner *diagnoseRunner) error {
	addr := viper.GetString("http.addr")
	authToken := viper.GetString("http.auth_token")

	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           newHTTPHandler(srv, authToken, secondsSetting("http.session_timeout_seconds")),
		ReadHeaderTimeout: secondsSetting("http.read_header_timeout_seconds"),
	}

	logrus.WithFields(logrus.Fields{
		"addr":       addr,
		"mcp_url":    "http://<host>" + addr + "/",
		"health_url": "http://<host>" + addr + "/health",
		"auth":       authToken != "",
	}).Info("MCP server ready")

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	return serveUntilDone(ctx, httpSrv, runner, secondsSetting("http.shutdown_timeout_seconds"))
}

// serveUntilDone runs httpSrv until ctx is done, then shuts it and the
// diagnose runner down within shutdownTimeout.
func serveUntilDone(ctx context.Context, httpSrv *http.Server, runner *diagnoseRunner, shutdownTimeout time.Duration) error {
	errc := make(chan error, 1)
	go func() { errc <- httpSrv.ListenAndServe() }()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	logrus.WithField("timeout", shutdownTimeout).Info("shutting down: no new connections; waiting for in-flight work")

	sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	var wg sync.WaitGroup
	if runner != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runner.shutdown(sctx)
		}()
	}
	if err := httpSrv.Shutdown(sctx); err != nil {
		// Long-lived streams (e.g. an idle SSE GET) outlast the wait.
		logrus.WithError(err).Warn("shutdown wait ended; closing remaining connections")
		_ = httpSrv.Close()
	}
	wg.Wait()
	if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	logrus.Info("shutdown complete")
	return nil
}

// newHTTPHandler returns the routes of the HTTP server, wrapped in its middleware.
// MCP sessions idle for sessionTimeout are closed (0 = never).
func newHTTPHandler(srv *mcp.Server, authToken string, sessionTimeout time.Duration) http.Handler {
	mux := http.NewServeMux()

	// Health check — no auth required; used by k8s probes and connectivity tests.
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})

	// MCP streamable HTTP transport.
	// Client sends POST / with Accept: application/json, text/event-stream
	streamHandler := sessionLoggingMiddleware(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return srv
	}, &mcp.StreamableHTTPOptions{
		SessionTimeout: sessionTimeout,
		// Cancel a tool call when its HTTP request ends (clients on protocol
		// 2026-07-28 or later; older clients cancel with notifications/cancelled).
		PropagateRequestCancellation: true,
	}))

	if authToken != "" {
		mux.Handle("/", bearerAuthMiddleware(authToken, streamHandler))
		logrus.Info("HTTP authentication enabled (bearer token)")
	} else {
		mux.Handle("/", streamHandler)
		logrus.Warn("HTTP authentication disabled (no auth_token configured)")
	}

	// Reject cross-origin requests from browsers. Clients that are not browsers send
	// no Origin or Sec-Fetch-Site header, so the check lets them through.
	originCheck := http.NewCrossOriginProtection()
	originCheck.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logrus.WithFields(logrus.Fields{
			"remote_addr": r.RemoteAddr,
			"origin":      r.Header.Get("Origin"),
		}).Warn("Rejected cross-origin request")
		http.Error(w, "Forbidden", http.StatusForbidden)
	}))

	return requestLoggingMiddleware(originCheck.Handler(mux))
}

// requestLoggingMiddleware logs every incoming HTTP request (except health checks).
func requestLoggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Skip health-check noise (ELB + kube-probe poll every few seconds).
		if r.URL.Path != "/health" {
			logrus.WithFields(logrus.Fields{
				"method":      r.Method,
				"path":        r.URL.RequestURI(),
				"remote_addr": r.RemoteAddr,
				"user_agent":  r.Header.Get("User-Agent"),
				"accept":      r.Header.Get("Accept"),
				"origin":      r.Header.Get("Origin"),
				"has_auth":    r.Header.Get("Authorization") != "",
			}).Debug("Incoming request")
		}
		next.ServeHTTP(w, r)
	})
}

// sessionLoggingMiddleware logs each new MCP session. The SDK calls its getServer
// callback on every request, so that callback cannot tell when a session opens.
func sessionLoggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r)
		if r.Header.Get("Mcp-Session-Id") == "" && w.Header().Get("Mcp-Session-Id") != "" {
			logrus.WithFields(logrus.Fields{
				"remote_addr": r.RemoteAddr,
				"user_agent":  r.Header.Get("User-Agent"),
			}).Info("New MCP session opened")
		}
	})
}

// bearerAuthMiddleware rejects requests that do not carry the expected Bearer token.
func bearerAuthMiddleware(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		presented, ok := strings.CutPrefix(auth, "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(presented), []byte(token)) != 1 {
			logrus.WithFields(logrus.Fields{
				"remote_addr": r.RemoteAddr,
				"path":        r.URL.Path,
				"method":      r.Method,
				"has_auth":    auth != "",
			}).Warn("Rejected unauthorized request")
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// summarizeRows renders a compact, human-friendly summary of results.
// - If 0 rows: "no rows"
// - If 1 row: print key=value pairs (enhance common units)
// - If few rows (<=5): print each row on a line with k=v pairs
// - Else: print count and first row preview
func summarizeRows(rows []map[string]interface{}) string {
	if len(rows) == 0 {
		return "no rows"
	}
	if len(rows) == 1 {
		return formatRow(rows[0])
	}
	if len(rows) <= 5 {
		var b strings.Builder
		for i := range rows {
			if i > 0 {
				b.WriteString("\n")
			}
			b.WriteString(formatRow(rows[i]))
		}
		return b.String()
	}
	// many rows: show count and a preview of the first row
	return fmt.Sprintf("rows: %d\nfirst: %s", len(rows), formatRow(rows[0]))
}

func formatRow(row map[string]interface{}) string {
	// stable key order
	keys := make([]string, 0, len(row))
	for k := range row {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		v := row[k]
		parts = append(parts, fmt.Sprintf("%s=%s", k, prettyValue(k, v)))
	}
	return strings.Join(parts, " ")
}

func prettyValue(key string, v interface{}) string {
	// Special-case time units
	lk := strings.ToLower(key)
	switch x := v.(type) {
	case int64:
		return prettyNumericWithUnits(lk, float64(x))
	case uint64:
		// lossless for values < 2^53 (~9e15), acceptable for rendering
		f := float64(x)
		return prettyNumericWithUnits(lk, f)
	case int, int32, uint32, uint16, uint8, int16, int8:
		return fmt.Sprintf("%v", v)
	case float64, float32:
		return fmt.Sprintf("%v", v)
	case string:
		return x
	case nil:
		return "null"
	default:
		return fmt.Sprintf("%v", v)
	}
}

func prettyNumericWithUnits(lkey string, val float64) string {
	if strings.Contains(lkey, "second") || strings.HasSuffix(lkey, "_seconds") || strings.HasSuffix(lkey, "seconds") {
		return fmt.Sprintf("%ss", trimFloat(val))
	}
	if strings.Contains(lkey, "microsecond") {
		// render both microseconds and seconds
		secs := val / 1_000_000.0
		return fmt.Sprintf("%.0fµs (%.3fs)", val, secs)
	}
	if strings.Contains(lkey, "millisecond") {
		secs := val / 1_000.0
		return fmt.Sprintf("%.0fms (%.3fs)", val, secs)
	}
	if strings.Contains(lkey, "nanosecond") {
		secs := val / 1_000_000_000.0
		return fmt.Sprintf("%.0fns (%.3fs)", val, secs)
	}
	if strings.Contains(lkey, "bytes") || strings.HasSuffix(lkey, "_bytes") {
		return humanBytes(val)
	}
	return trimFloat(val)
}

func trimFloat(val float64) string {
	if math.IsNaN(val) || math.IsInf(val, 0) {
		return fmt.Sprintf("%v", val)
	}
	if val == math.Trunc(val) {
		return fmt.Sprintf("%.0f", val)
	}
	return fmt.Sprintf("%.6g", val)
}

func humanBytes(val float64) string {
	if val < 1024 {
		return fmt.Sprintf("%.0f B", val)
	}
	units := []string{"KB", "MB", "GB", "TB", "PB"}
	v := val
	i := 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	return fmt.Sprintf("%.2f %s", v, units[i])
}
