package main

import (
	"slices"
	"strings"
	"testing"
)

func TestStdinChannels(t *testing.T) {
	const base = `slack_bot_token = "bot"
slack_app_token = "app"
allowed_user_ids = ["B1"]
[[commands]]
keyword = "read"
command = "cat"
`
	for _, mode := range []string{"stdin", "oneshot", "command"} {
		t.Run(mode, func(t *testing.T) {
			cfg := &Config{NumWorkers: 1}
			if err := decodeConfig(strings.NewReader(base+`interaction = "`+mode+`"
stdin_channels = ["C1", "C2"]`), cfg); err != nil {
				t.Fatal(err)
			}
			err := resolveConfig(cfg)
			if mode != "stdin" {
				if err == nil || !strings.Contains(err.Error(), "stdin_channels") {
					t.Fatalf("unexpected validation result: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			reply := cfg.ListenerConfigs[1]
			if !slices.Equal(reply.StdinChannels, []string{"C1", "C2"}) || !slices.Equal(reply.AllowedUserIDs, []string{"B1"}) {
				t.Fatalf("reply policy: %+v", reply)
			}
		})
	}
}
