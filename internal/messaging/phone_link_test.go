package messaging

import (
	"testing"

	"github.com/slack-go/slack"
)

func TestLinkPhoneNumbers(t *testing.T) {
	tests := map[string]string{
		"電話: 03-1234-5678 / 090-1234-5678":                "電話: <tel:03-1234-5678|03-1234-5678> / <tel:090-1234-5678|090-1234-5678>",
		"0120-123-456":                                    "<tel:0120-123-456|0120-123-456>",
		"123-03-1234-5678-9":                              "123-03-1234-5678-9",
		"<https://example.com/03-1234-5678|03-1234-5678>": "<https://example.com/03-1234-5678|03-1234-5678>",
		"https://example.com/03-1234-5678":                "https://example.com/03-1234-5678",
		"tel:03-1234-5678":                                "tel:03-1234-5678",
		"[03-1234-5678](https://example.com)":             "[03-1234-5678](https://example.com)",
		"`03-1234-5678`":                                  "`03-1234-5678`",
		"```\n03-1234-5678\n``` 03-1234-5678":             "```\n03-1234-5678\n``` <tel:03-1234-5678|03-1234-5678>",
		"03-12-3456":                                      "03-12-3456",
	}
	for input, want := range tests {
		if got := linkPhoneNumbers(input, false); got != want {
			t.Errorf("linkPhoneNumbers(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestPhoneLinksInOutputFormats(t *testing.T) {
	tests := []struct{ format, want string }{
		{OutputFormatPlain, "<tel:03-1234-5678|03-1234-5678>"},
		{OutputFormatMonospaced, "```03-1234-5678```"},
		{OutputFormatMarkdown, "[03-1234-5678](tel:03-1234-5678)"},
	}
	for _, tt := range tests {
		t.Run(tt.format, func(t *testing.T) {
			output := &slackOutputEvent{Text: "03-1234-5678", ReplyConfig: &ReplyConfig{OutputFormat: tt.format}}
			attachment := buildTextAttachment(output)
			got := attachment.Text
			if tt.format == OutputFormatMarkdown {
				got = attachment.Blocks.BlockSet[0].(*slack.MarkdownBlock).Text
			}
			if got != tt.want {
				t.Errorf("text = %q, want %q", got, tt.want)
			}
			block := buildTextBlock(output)
			if tt.format == OutputFormatMarkdown {
				got = block.(*slack.MarkdownBlock).Text
			} else {
				got = block.(*slack.SectionBlock).Text.Text
			}
			if got != tt.want {
				t.Errorf("block text = %q, want %q", got, tt.want)
			}
		})
	}
}
