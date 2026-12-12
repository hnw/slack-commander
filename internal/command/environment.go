package command

import (
	"context"
	"strings"

	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

const (
	slackChannelIDEnvironment = "SLACK_CHANNEL_ID"
	slackThreadTSEnvironment  = "SLACK_THREAD_TS"
)

type environmentSetter interface {
	SetEnv([]string)
}

func setSlackContextEnvironment(command Cmd, conversation ConversationID) {
	if conversation.ChannelID == "" || conversation.RootTimestamp == "" {
		return
	}
	setter, ok := command.(environmentSetter)
	if !ok {
		return
	}
	setter.SetEnv([]string{
		slackChannelIDEnvironment + "=" + conversation.ChannelID,
		slackThreadTSEnvironment + "=" + conversation.RootTimestamp,
	})
}

func mergeEnvironment(base, overrides []string) []string {
	overrideKeys := make(map[string]struct{}, len(overrides))
	for _, value := range overrides {
		overrideKeys[environmentKey(value)] = struct{}{}
	}
	merged := make([]string, 0, len(base)+len(overrides))
	for _, value := range base {
		if _, overridden := overrideKeys[environmentKey(value)]; !overridden {
			merged = append(merged, value)
		}
	}
	return append(merged, overrides...)
}

func setTraceEnvironment(ctx context.Context, command Cmd) {
	setter, ok := command.(environmentSetter)
	if !ok || !trace.SpanContextFromContext(ctx).IsValid() {
		return
	}
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(ctx, carrier)
	setter.SetEnv([]string{
		"TRACEPARENT=" + carrier.Get("traceparent"),
		"TRACESTATE=" + carrier.Get("tracestate"),
	})
}

func environmentKey(value string) string {
	key, _, _ := strings.Cut(value, "=")
	return key
}
