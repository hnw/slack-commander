package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/slack-go/slack"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace/noop"
	collecttrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"

	"github.com/hnw/slack-commander/internal/command"
	"github.com/hnw/slack-commander/internal/messaging"
)

func TestStderrTrace(t *testing.T) {
	t.Setenv("TRACEPARENT", "inherited-traceparent")
	t.Setenv("TRACESTATE", "inherited-tracestate")
	for _, scenario := range []struct {
		name, delay, color string
		isError            bool
	}{
		{"immediate", "", "#E01E5A", true},
		{"delayed", "; sleep 0.4", "#808080", false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			previous := otel.GetTracerProvider()
			t.Cleanup(func() { otel.SetTracerProvider(previous) })

			t.Run("disabled", func(t *testing.T) {
				otel.SetTracerProvider(noop.NewTracerProvider())
				env := runStderrTraceCommand(t, scenario.delay, scenario.color)
				if env != "inherited-traceparent\ninherited-tracestate\n" {
					t.Fatalf("disabled child environment = %q", env)
				}
			})

			t.Run("enabled", func(t *testing.T) {
				recorder := tracetest.NewSpanRecorder()
				provider := sdktrace.NewTracerProvider(
					sdktrace.WithSpanProcessor(recorder),
					sdktrace.WithSampler(sdktrace.AlwaysSample()),
				)
				otel.SetTracerProvider(provider)
				env := runStderrTraceCommand(t, scenario.delay, scenario.color)
				checkStderrTrace(t, recorder.Ended(), env, scenario.color, scenario.isError)
			})
		})
	}
}

func TestOTLPTraceExportOnShutdown(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "")
	t.Setenv("OTEL_SDK_DISABLED", "false")
	t.Setenv("OTEL_TRACES_SAMPLER", "always_on")

	if provider, err := newTraceProvider(t.Context()); err != nil || provider != nil {
		t.Fatalf("OTLP without endpoint: provider = %v, error = %v", provider, err)
	}

	t.Run("http", func(t *testing.T) {
		received := make(chan struct{}, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			size, err := io.Copy(io.Discard, r.Body)
			if r.Method != http.MethodPost || r.URL.Path != "/v1/traces" ||
				r.Header.Get("Content-Type") != "application/x-protobuf" || err != nil || size == 0 {
				t.Errorf("unexpected OTLP/HTTP request: %s %s (%d bytes, error: %v)", r.Method, r.URL.Path, size, err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			received <- struct{}{}
			w.Header().Set("Content-Type", "application/x-protobuf")
		}))
		defer server.Close()
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", server.URL)
		exportTraceOnShutdown(t)
		select {
		case <-received:
		default:
			t.Fatal("OTLP/HTTP request missing")
		}
	})

	t.Run("grpc", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		server := grpc.NewServer()
		t.Cleanup(server.Stop)
		received := make(chan *collecttrace.ExportTraceServiceRequest, 1)
		collecttrace.RegisterTraceServiceServer(server, &grpcTraceReceiver{received: received})
		go func() { _ = server.Serve(listener) }()

		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
		t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://"+listener.Addr().String())
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "grpc")
		exportTraceOnShutdown(t)
		select {
		case request := <-received:
			if len(request.ResourceSpans) != 1 {
				t.Fatalf("unexpected gRPC trace payload: %v", request)
			}
		default:
			t.Fatal("OTLP/gRPC request missing")
		}
	})
}

func exportTraceOnShutdown(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	provider, err := newTraceProvider(ctx)
	if err != nil || provider == nil {
		t.Fatalf("could not initialize trace provider: %v", err)
	}
	_, span := provider.Tracer("test").Start(ctx, "shutdown-test")
	span.End()
	if err := provider.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

type grpcTraceReceiver struct {
	collecttrace.UnimplementedTraceServiceServer
	received chan<- *collecttrace.ExportTraceServiceRequest
}

func (r *grpcTraceReceiver) Export(_ context.Context, request *collecttrace.ExportTraceServiceRequest) (*collecttrace.ExportTraceServiceResponse, error) {
	r.received <- request
	return &collecttrace.ExportTraceServiceResponse{}, nil
}

func runStderrTraceCommand(t *testing.T, delay, color string) string {
	t.Helper()
	output := messaging.NewSlackOutput(2)
	posts, closeOutput := captureSlackOutput(t, output)
	path := filepath.Join(t.TempDir(), "trace-context")
	script := `printf "%s\n%s\n" "$TRACEPARENT" "$TRACESTATE" > "$1"; printf failure >&2` + delay + "; exit 7"
	root := &RawCommandConfig{
		RawMatcherConfig: command.RawMatcherConfig{Keyword: "fail"},
		RawRunnerConfig:  command.RawRunnerConfig{Command: "/bin/sh -c '" + script + "' sh " + strconv.Quote(path)},
	}
	cfg := validTestConfig(root)
	interval := Duration(100 * time.Millisecond)
	cfg.OutputFlushInterval = &interval
	if err := resolveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	input := &command.CommandInput{
		ConversationID: command.ConversationID{ChannelID: "C", RootTimestamp: "1"},
		MessageID:      command.MessageID{ChannelID: "C", Timestamp: "2"},
		Commands: []command.ResolvedCommand{{
			Command: buildCommand(cfg.commandConfigs[0], newRunnerFactory(), output.NewCommandOutput),
		}},
	}
	command.NewExecutor().Execute(t.Context(), input, nil)
	post := receiveSlackPost(t, posts)
	closeOutput()
	var attachments []slack.Attachment
	if err := json.Unmarshal([]byte(post.Get("attachments")), &attachments); err != nil {
		t.Fatal(err)
	}
	if len(attachments) != 1 || attachments[0].Color != color || attachments[0].Text != "failure" {
		t.Fatalf("unexpected Slack attachments: %+v", attachments)
	}
	env, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	return string(env)
}

func checkStderrTrace(t *testing.T, ended []sdktrace.ReadOnlySpan, env, color string, isError bool) {
	t.Helper()
	spans := make(map[string]sdktrace.ReadOnlySpan, len(ended))
	for _, span := range ended {
		spans[span.Name()] = span
	}
	execute, run, post := spans["command.execute"], spans["command.run"], spans["slack.post_message"]
	if len(ended) != 3 || execute == nil || run == nil || post == nil {
		t.Fatalf("unexpected spans: %v", spans)
	}
	for _, span := range []sdktrace.ReadOnlySpan{execute, run} {
		if !slices.Contains(span.Attributes(), attribute.String("command.keyword", "fail")) {
			t.Fatalf("%s attributes = %v", span.Name(), span.Attributes())
		}
	}
	for _, child := range []sdktrace.ReadOnlySpan{run, post} {
		if child.SpanContext().TraceID() != execute.SpanContext().TraceID() || child.Parent().SpanID() != execute.SpanContext().SpanID() {
			t.Fatalf("%s is not a child of command.execute", child.Name())
		}
	}
	wantEnv := "00-" + run.SpanContext().TraceID().String() + "-" + run.SpanContext().SpanID().String() + "-01\n\n"
	if env != wantEnv || !slices.Contains(run.Attributes(), attribute.Int("command.exit_code", 7)) {
		t.Fatalf("child environment = %q, run attributes = %v", env, run.Attributes())
	}
	if !slices.Contains(post.Attributes(), attribute.String("slack.attachment.color", color)) {
		t.Fatalf("Slack span attributes = %v", post.Attributes())
	}
	checkStderrEvents(t, execute.Events(), run.EndTime(), post.StartTime(), isError)
}

func checkStderrEvents(t *testing.T, events []sdktrace.Event, exitTime, postTime time.Time, isError bool) {
	t.Helper()
	if len(events) != 2 || events[0].Name != "output.receive" || events[1].Name != "output.flush" {
		t.Fatalf("output events = %v", events)
	}
	receive, flush := events[0], events[1]
	for _, event := range events {
		if !slices.Contains(event.Attributes, attribute.String("output.stream", "stderr")) ||
			!slices.Contains(event.Attributes, attribute.Int("output.size_bytes", len("failure"))) {
			t.Fatalf("%s attributes = %v", event.Name, event.Attributes)
		}
	}
	if !slices.Contains(flush.Attributes, attribute.Bool("output.error", isError)) ||
		exitTime.Before(receive.Time) || flush.Time.Before(receive.Time) || postTime.Before(flush.Time) ||
		flush.Time.After(exitTime) != isError {
		t.Fatalf("output events = %v; runner returned at %s; Slack post started at %s", events, exitTime, postTime)
	}
}
