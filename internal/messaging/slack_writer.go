package messaging

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/socketmode"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

func slackWriter(ctx context.Context, smc *socketmode.Client, outputQueue <-chan *slackOutputEvent) {
	runningProcess := 0
	for {
		select {
		case output, ok := <-outputQueue: // closeされると ok が false になる
			if !ok {
				return
			}
			runningProcess = handleOutput(smc, output, runningProcess)
		case <-ctx.Done():
			for output := range outputQueue {
				runningProcess = handleOutput(smc, output, runningProcess)
			}
			return
		}
	}
}

func handleOutput(smc *socketmode.Client, output *slackOutputEvent, runningProcess int) int {
	if output.Spawned {
		runningProcess++
		if err := addReaction(smc, output, "eyes"); err != nil {
			smc.Debugf("[ERROR] addReaction: %s\n", err)
		}
	} else if output.Finished {
		runningProcess--
		if output.ExitCode == 0 {
			if err := addReaction(smc, output, "white_check_mark"); err != nil {
				smc.Debugf("[ERROR] addReaction: %s\n", err)
			}
		} else {
			if err := addReaction(smc, output, "x"); err != nil {
				smc.Debugf("[ERROR] addReaction: %s\n", err)
			}
		}
		if err := removeReaction(smc, output, "eyes"); err != nil {
			smc.Debugf("[ERROR] removeReaction: %s\n", err)
		}
	}
	if hasMeaningfulText(output) {
		if err := postMessage(smc, output); err != nil {
			smc.Debugf("[ERROR] postMessage: %s\n", err)
		}
	}
	if output.ImageData != nil {
		if err := uploadImage(smc, output); err != nil {
			smc.Debugf("[ERROR] uploadImage: %s\n", err)
		}
	}
	return runningProcess
}

func addReaction(smc *socketmode.Client, output *slackOutputEvent, name string) error {
	ch := getReactionChannel(output)
	ts := getReactionTimestamp(output)
	item := slack.NewRefToMessage(ch, ts)
	return smc.AddReaction(name, item)
}

func removeReaction(smc *socketmode.Client, output *slackOutputEvent, name string) error {
	ch := getReactionChannel(output)
	ts := getReactionTimestamp(output)
	item := slack.NewRefToMessage(ch, ts)
	return smc.RemoveReaction(name, item)
}

func postMessage(smc *socketmode.Client, output *slackOutputEvent) error {
	if !hasMeaningfulText(output) {
		return nil
	}
	cfg := getConfig(output)
	params := slack.PostMessageParameters{
		Username:        cfg.Username,
		IconEmoji:       cfg.IconEmoji,
		IconURL:         cfg.IconURL,
		ThreadTimestamp: getThreadTimestamp(output),
		ReplyBroadcast:  getReplyBroadcast(output),
	}
	attachment := buildTextAttachment(output)
	msgOptParams := slack.MsgOptionPostMessageParameters(params)
	msgOptAttachment := slack.MsgOptionAttachments(attachment)
	if err := sendSlackMessage(smc, output, attachment.Color, msgOptParams, msgOptAttachment); err != nil {
		smc.Debugf("[ERROR] %s\n", err)
		return err
	}
	return nil
}

func postMessageWithImageBlock(
	smc *socketmode.Client,
	output *slackOutputEvent,
	fileID string,
) error {
	cfg := getConfig(output)
	params := slack.PostMessageParameters{
		Username:        cfg.Username,
		IconEmoji:       cfg.IconEmoji,
		IconURL:         cfg.IconURL,
		ThreadTimestamp: getThreadTimestamp(output),
		ReplyBroadcast:  getReplyBroadcast(output),
	}
	msgOpts := []slack.MsgOption{slack.MsgOptionPostMessageParameters(params)}

	blocks := []slack.Block{}
	if hasMeaningfulText(output) {
		blocks = append(blocks, buildTextBlock(output))
	}
	altText := "image output"
	blocks = append(
		blocks,
		slack.NewImageBlockSlackFile(&slack.SlackFileObject{ID: fileID}, altText, "", nil),
	)
	msgOpts = append(msgOpts, slack.MsgOptionBlocks(blocks...))

	if hasMeaningfulText(output) {
		msgOpts = append(msgOpts, slack.MsgOptionText(output.Text, false))
	}

	return sendSlackMessage(smc, output, "", msgOpts...)
}

func sendSlackMessage(smc *socketmode.Client, output *slackOutputEvent, color string, options ...slack.MsgOption) error {
	ctx := context.Background()
	if output.traceContext.IsValid() {
		ctx = trace.ContextWithSpanContext(ctx, output.traceContext)
		var span trace.Span
		ctx, span = otel.Tracer("slack-commander").Start(ctx, "slack.post_message", trace.WithSpanKind(trace.SpanKindClient))
		defer span.End()
		if color != "" {
			span.SetAttributes(attribute.String("slack.attachment.color", color))
		}
	}
	_, _, err := smc.PostMessageContext(ctx, getOutputChannel(output), options...)
	if err != nil {
		trace.SpanFromContext(ctx).SetStatus(codes.Error, "")
	}
	return err
}

func uploadImage(smc *socketmode.Client, output *slackOutputEvent) error {
	cfg := getConfig(output)
	params := slack.UploadFileParameters{
		Reader:   bytes.NewReader(output.ImageData),
		FileSize: len(output.ImageData),
		Filename: "output.png",
		Title:    cfg.Username + " output",
	}
	fileSummary, err := smc.UploadFile(params)
	if err != nil {
		return err
	}
	if fileSummary == nil || fileSummary.ID == "" {
		return fmt.Errorf("uploadImage: missing file ID")
	}
	var lastErr error
	delay := 200 * time.Millisecond
	for attempt := 1; attempt <= 5; attempt++ {
		if attempt > 1 {
			time.Sleep(delay)
			delay *= 2
		}
		if err := postMessageWithImageBlock(smc, output, fileSummary.ID); err != nil {
			lastErr = err
			if isInvalidBlocks(err) {
				smc.Debugf("[WARN] uploadImage: invalid_blocks (attempt %d/5)\n", attempt)
				continue
			}
			return err
		}
		return nil
	}
	return lastErr
}

func isInvalidBlocks(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "invalid_blocks")
}

func hasMeaningfulText(output *slackOutputEvent) bool {
	return strings.TrimSpace(output.Text) != ""
}

func getConfig(output *slackOutputEvent) *ReplyConfig {
	if output.ReplyConfig == nil {
		return NewSystemReplyConfig(nil)
	}
	return output.ReplyConfig
}

func getThreadTimestamp(output *slackOutputEvent) string {
	return output.ConversationID.RootTimestamp
}

func getReactionTimestamp(output *slackOutputEvent) string {
	return output.MessageID.Timestamp
}

func buildTextAttachment(output *slackOutputEvent) slack.Attachment {
	attachment := slack.Attachment{Color: getColor(output)}
	switch getConfig(output).OutputFormat {
	case OutputFormatMonospaced:
		attachment.Text = fmt.Sprintf("```%s```", output.Text)
	case OutputFormatMarkdown:
		attachment.Blocks = slack.Blocks{
			BlockSet: []slack.Block{slack.NewMarkdownBlock("", linkPhoneNumbers(output.Text, true))},
		}
	default:
		attachment.Text = linkPhoneNumbers(output.Text, false)
	}
	return attachment
}

func buildTextBlock(output *slackOutputEvent) slack.Block {
	switch getConfig(output).OutputFormat {
	case OutputFormatMarkdown:
		return slack.NewMarkdownBlock("", linkPhoneNumbers(output.Text, true))
	case OutputFormatMonospaced:
		textObj := slack.NewTextBlockObject("mrkdwn", fmt.Sprintf("```%s```", output.Text), false, false)
		return slack.NewSectionBlock(textObj, nil, nil)
	default:
		textObj := slack.NewTextBlockObject("mrkdwn", linkPhoneNumbers(output.Text, false), false, false)
		return slack.NewSectionBlock(textObj, nil, nil)
	}
}

var (
	phoneCandidate = regexp.MustCompile(`0[0-9]{1,3}-[0-9]{1,4}-[0-9]{3,4}`)
	existingMarkup = regexp.MustCompile("(?s:```.*?```)|<[^>]*>|(?:https?://|tel:)[^\\s<>]+|\\[[^]\\n]*\\]\\([^ )\\n]*\\)|`[^`\\n]*`")
)

func linkPhoneNumbers(text string, markdown bool) string {
	var result strings.Builder
	last := 0
	protected := existingMarkup.FindAllStringIndex(text, -1)
	for _, loc := range phoneCandidate.FindAllStringIndex(text, -1) {
		start, end := loc[0], loc[1]
		number := text[start:end]
		digits := len(number) - 2
		if (digits != 10 && digits != 11) || (start > 0 && strings.ContainsRune("0123456789-", rune(text[start-1]))) || (end < len(text) && strings.ContainsRune("0123456789-", rune(text[end]))) {
			continue
		}
		insideMarkup := false
		for _, span := range protected {
			if start >= span[0] && start < span[1] {
				insideMarkup = true
				break
			}
		}
		if insideMarkup {
			continue
		}
		result.WriteString(text[last:start])
		if markdown {
			fmt.Fprintf(&result, "[%s](tel:%s)", number, number)
		} else {
			fmt.Fprintf(&result, "<tel:%s|%s>", number, number)
		}
		last = end
	}
	result.WriteString(text[last:])
	return result.String()
}

func getReplyBroadcast(output *slackOutputEvent) bool {
	cfg := getConfig(output)
	if cfg.ReplyBroadcast == nil {
		return true
	}
	return *cfg.ReplyBroadcast
}

const (
	stdoutColor       = "#2EB67D"
	stderrColor       = "#E01E5A"
	stderrNormalColor = "#808080"
)

func getColor(output *slackOutputEvent) string {
	if output.IsErrOut {
		return stderrColor
	}
	if output.IsStderr {
		return stderrNormalColor
	}
	return stdoutColor
}

func getOutputChannel(output *slackOutputEvent) string {
	return output.ConversationID.ChannelID
}

func getReactionChannel(output *slackOutputEvent) string {
	return output.MessageID.ChannelID
}
