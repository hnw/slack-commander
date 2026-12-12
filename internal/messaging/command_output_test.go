package messaging

import (
	"reflect"
	"testing"
	"time"

	"github.com/hnw/slack-commander/internal/command"
)

func TestSlackCommandOutputStreamsAndLifecycle(t *testing.T) {
	pipeline := NewSlackOutput(10)
	queue := pipeline.events
	broadcast := false
	reply := ReplyConfig{Username: "command", IconEmoji: ":robot_face:", OutputFormat: OutputFormatMarkdown, ReplyBroadcast: &broadcast}
	handler := pipeline.NewCommandOutput(reply, time.Hour)
	c := command.ConversationID{ChannelID: "C", RootTimestamp: "1"}
	m := command.MessageID{ChannelID: "C", Timestamp: "2"}
	handler.Start(c, m)
	stdout, stderr := handler.Stdout(t.Context(), c, m), handler.Stderr(t.Context(), c, m)
	_, _ = stdout.Write([]byte("out"))
	_, _ = stderr.Write([]byte("err"))
	if len(queue) != 1 {
		t.Fatal("output bypassed flush interval")
	}
	if err := stdout.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := stderr.Flush(); err != nil {
		t.Fatal(err)
	}
	handler.Finish(c, m, 7)
	want := []*slackOutputEvent{
		{ConversationID: c, MessageID: m, Spawned: true},
		{ConversationID: c, MessageID: m, ReplyConfig: &reply, Text: "out"},
		{ConversationID: c, MessageID: m, ReplyConfig: &reply, Text: "err", IsStderr: true},
		{ConversationID: c, MessageID: m, Finished: true, ExitCode: 7},
	}
	for _, expected := range want {
		if got := <-queue; !reflect.DeepEqual(got, expected) {
			t.Fatalf("output = %#v, want %#v", got, expected)
		}
	}
}

func TestSlackCommandOutputSystemErrors(t *testing.T) {
	broadcast := false
	reply := ReplyConfig{Username: "custom", IconEmoji: ":robot_face:", IconURL: "https://example.com/icon.png", OutputFormat: OutputFormatMarkdown, ReplyBroadcast: &broadcast}
	c, m := command.ConversationID{ChannelID: "C", RootTimestamp: "1"}, command.MessageID{ChannelID: "C", Timestamp: "2"}
	for _, tc := range []struct {
		name   string
		kind   command.SystemErrorKind
		config *ReplyConfig
		code   int
	}{
		{name: "parse", kind: command.SystemErrorParse, config: &ReplyConfig{Username: "Slack commander", IconEmoji: ":ghost:", ReplyBroadcast: &broadcast}, code: 2},
		{name: "not found", kind: command.SystemErrorCommandNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pipeline := NewSlackOutput(1)
			queue := pipeline.events
			handler := pipeline.NewCommandOutput(reply, time.Hour)
			handler.SystemError(c, m, "error", tc.kind)
			got := <-queue
			want := &slackOutputEvent{ConversationID: c, MessageID: m, Text: "error", IsErrOut: true, IsStderr: tc.kind == command.SystemErrorCommandNotFound, ReplyConfig: tc.config, ExitCode: tc.code}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("error output = %#v, want %#v", got, want)
			}
			if tc.kind == command.SystemErrorCommandNotFound && !reflect.DeepEqual(getConfig(got), NewSystemReplyConfig(nil)) {
				t.Fatal("not found used command-specific settings")
			}
		})
	}
}
