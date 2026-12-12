package command

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/propagation"
)

func TestComposeRunTransfersStreamsAndExitCode(t *testing.T) {
	if os.Getenv("SLACK_COMMANDER_COMPOSE_INTEGRATION") != "1" {
		t.Skip("set SLACK_COMMANDER_COMPOSE_INTEGRATION=1 to run with Docker")
	}
	dir := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(dir, "compose.yaml"),
		[]byte("services:\n  app:\n    image: busybox:1.36\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, tt := range []struct {
		name     string
		command  string
		wildcard []string
		wantCode int
		wantOut  string
		wantErr  string
		traceEnv bool
	}{
		{
			name:     "success",
			command:  `app /bin/sh -c 'printf out; printf err >&2'`,
			wantCode: 0,
			wantOut:  "out",
			wantErr:  "err",
		},
		{
			name:     "non zero exit",
			command:  `app /bin/sh -c 'printf out; exit 3'`,
			wantCode: 3,
			wantOut:  "out",
		},
		{name: "multiline wildcard", command: "app echo * *", wildcard: []string{"foo", "bar\nbody\n"}, wantOut: "foo bar\nbody\n foo bar\nbody\n\n"},
		{
			name:     "W3C Trace Context",
			command:  `app /bin/sh -c 'printf "%s\n%s\n" "$TRACEPARENT" "$TRACESTATE"'`,
			wantOut:  "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01\nvendor=opaque\n",
			traceEnv: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			command := NewComposeRunner(RunnerConfig{RawRunnerConfig: RawRunnerConfig{Command: tt.command}}, dir).CommandContext(ctx, tt.wildcard, tt.wildcard != nil)
			if tt.traceEnv {
				traceCtx := propagation.TraceContext{}.Extract(ctx, propagation.MapCarrier{
					"traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
					"tracestate":  "vendor=opaque",
				})
				setTraceEnvironment(traceCtx, command)
			}
			var stdout, stderr bytes.Buffer
			command.SetStdout(&stdout)
			command.SetStderr(&stderr)
			if code := command.Run(); code != tt.wantCode {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
			if got := stdout.String(); got != tt.wantOut {
				t.Fatalf("stdout=%q", got)
			}
			if got := stderr.String(); !strings.Contains(got, tt.wantErr) {
				t.Fatalf("stderr=%q", got)
			}
		})
	}
}

func TestComposeStdinForwardsInitialAndReply(t *testing.T) {
	if os.Getenv("SLACK_COMMANDER_COMPOSE_INTEGRATION") != "1" {
		t.Skip("set SLACK_COMMANDER_COMPOSE_INTEGRATION=1 to run with Docker")
	}
	dir := t.TempDir()
	composeFile := []byte("services:\n  app:\n    image: busybox:1.36\n")
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), composeFile, 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var registry testThreadRegistry
	key := ConversationID{ChannelID: "C", RootTimestamp: "1"}
	config := RunnerConfig{RawRunnerConfig: RawRunnerConfig{Command: `app /bin/sh -c 'IFS= read -r first; IFS= read -r second; printf "%s|%s\n" "$first" "$second"'`}}
	command := NewComposeRunner(config, dir).CommandContext(ctx, nil, false)
	var output bytes.Buffer
	var stderr bytes.Buffer
	command.SetStdout(&output)
	command.SetStderr(&stderr)
	done := make(chan int, 1)
	go func() {
		done <- testRunWithInput(
			command,
			0,
			"initial",
			ConversationID{
				ChannelID:     key.ChannelID,
				RootTimestamp: key.RootTimestamp,
			},
			&registry,
		)
	}()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	var endpoint *InteractiveStdin
	for endpoint == nil {
		endpoint = registry.lookup(key)
		if endpoint != nil {
			break
		}
		select {
		case code := <-done:
			t.Fatalf(
				"compose exited before stdin was published: code=%d stderr=%q",
				code,
				stderr.String(),
			)
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("interactive stdin was not published: stderr=%q", stderr.String())
		}
	}
	if err := endpoint.TrySend("reply"); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		if code != 0 || output.String() != "initial|reply\n" {
			t.Fatalf("code=%d output=%q", code, output.String())
		}
	case <-ctx.Done():
		t.Fatal("compose command did not finish")
	}
	if registry.lookup(key) != nil {
		t.Fatal("registry entry survived compose exit")
	}
}

func TestComposeTTYProvidesTerminalAndMergedStream(t *testing.T) {
	if os.Getenv("SLACK_COMMANDER_COMPOSE_INTEGRATION") != "1" {
		t.Skip("set SLACK_COMMANDER_COMPOSE_INTEGRATION=1 to run with Docker")
	}
	dir := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(dir, "compose.yaml"),
		[]byte("services:\n  app:\n    image: busybox:1.36\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	config := RunnerConfig{RawRunnerConfig: RawRunnerConfig{Command: `app /bin/sh -c 'test -t 0 && test -t 1 && test -t 2; IFS= read -r line; printf "tty:%s" "$line"; printf :stderr >&2'`}}
	command := NewComposeRunner(config, dir).CommandContext(ctx, nil, false)
	command.(interface{ SetTTY() }).SetTTY()
	var output bytes.Buffer
	command.SetStdout(&output)
	command.SetStderr(&output)
	if code := command.(interface {
		RunWithStdin(func(io.WriteCloser)) int
	}).RunWithStdin(func(stdin io.WriteCloser) {
		if _, err := io.WriteString(stdin, "input\n"); err != nil {
			t.Error(err)
		}
	}); code != 0 {
		t.Fatalf("code=%d output=%q", code, output.String())
	}
	if got := output.String(); !strings.Contains(got, "tty:input:stderr") {
		t.Fatalf("output=%q", got)
	}
}

func TestComposeTTYCancellationRemovesThreadInput(t *testing.T) {
	if os.Getenv("SLACK_COMMANDER_COMPOSE_INTEGRATION") != "1" {
		t.Skip("set SLACK_COMMANDER_COMPOSE_INTEGRATION=1 to run with Docker")
	}
	dir := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(dir, "compose.yaml"),
		[]byte("services:\n  app:\n    image: busybox:1.36\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var registry testThreadRegistry
	key := ConversationID{ChannelID: "C", RootTimestamp: "1"}
	command := NewComposeRunner(RunnerConfig{RawRunnerConfig: RawRunnerConfig{Command: "app /bin/sh -c 'sleep 30'"}}, dir).CommandContext(ctx, nil, false)
	command.(interface{ SetTTY() }).SetTTY()
	var output bytes.Buffer
	command.SetStdout(&output)
	command.SetStderr(&output)
	done := make(chan int, 1)
	go func() {
		done <- testRunWithInput(
			command,
			0,
			"",
			ConversationID(key),
			&registry,
		)
	}()
	_ = waitForInteractiveStdin(t, &registry, key)
	cancel()
	select {
	case code := <-done:
		if code != 143 {
			t.Fatalf("code=%d output=%q", code, output.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("TTY compose command was not cancelled")
	}
	if registry.lookup(key) != nil {
		t.Fatal("TTY compose endpoint survived cancellation")
	}
}

func TestComposeStdinIdleEOF(t *testing.T) {
	if os.Getenv("SLACK_COMMANDER_COMPOSE_INTEGRATION") != "1" {
		t.Skip("set SLACK_COMMANDER_COMPOSE_INTEGRATION=1 to run with Docker")
	}
	dir := t.TempDir()
	composeFile := []byte("services:\n  app:\n    image: busybox:1.36\n")
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), composeFile, 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var registry testThreadRegistry
	key := ConversationID{ChannelID: "C", RootTimestamp: "1"}
	command := NewComposeRunner(RunnerConfig{RawRunnerConfig: RawRunnerConfig{Command: "app wc -l"}}, dir).CommandContext(ctx, nil, false)
	var output bytes.Buffer
	command.SetStdout(&output)
	done := make(chan int, 1)
	go func() {
		done <- testRunWithInput(
			command,
			time.Second,
			"initial",
			ConversationID{
				ChannelID:     key.ChannelID,
				RootTimestamp: key.RootTimestamp,
			},
			&registry,
		)
	}()
	select {
	case code := <-done:
		if code != 0 || output.String() != "1\n" {
			t.Fatalf("code=%d output=%q", code, output.String())
		}
	case <-ctx.Done():
		t.Fatal("compose command did not receive idle EOF")
	}
	if registry.lookup(key) != nil {
		t.Fatal("registry entry survived idle EOF")
	}
}
