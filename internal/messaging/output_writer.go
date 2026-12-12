package messaging

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"sync"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/hnw/slack-commander/internal/command"
)

// DefaultOutputFlushInterval is the maximum delay before buffered output is emitted.
const DefaultOutputFlushInterval = time.Second

type slackOutputStream struct {
	bufw          *bufio.Writer // 埋め込みにするとWriteメソッドの上書きができない場合があったのでメンバにしている
	raw           *rawWriter
	flushInterval time.Duration
	timer         *time.Timer
	timerSequence uint64
	mu            sync.Mutex
}

func newStdWriter(
	ch chan<- *slackOutputEvent,
	cfg *ReplyConfig,
	conversationID command.ConversationID,
	messageID command.MessageID,
	flushInterval time.Duration,
) *slackOutputStream {
	return newSlackOutputStream(ch, cfg, false, conversationID, messageID, flushInterval)
}

func newErrWriter(
	ch chan<- *slackOutputEvent,
	cfg *ReplyConfig,
	conversationID command.ConversationID,
	messageID command.MessageID,
	flushInterval time.Duration,
) *slackOutputStream {
	return newSlackOutputStream(ch, cfg, true, conversationID, messageID, flushInterval)
}

func newSlackOutputStream(
	ch chan<- *slackOutputEvent,
	cfg *ReplyConfig,
	isStderr bool,
	conversationID command.ConversationID,
	messageID command.MessageID,
	flushInterval time.Duration,
) *slackOutputStream {
	raw := newRawWriter(ch, cfg, false, conversationID, messageID)
	raw.IsStderr = isStderr
	return &slackOutputStream{
		bufw:          bufio.NewWriterSize(raw, 2048),
		raw:           raw,
		flushInterval: flushInterval,
	}
}

func (w *slackOutputStream) SetError(isError bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.raw.IsErrOut = isError
}

func (w *slackOutputStream) Write(data []byte) (n int, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(data) > 0 && w.raw.span.IsRecording() {
		w.raw.span.AddEvent("output.receive", trace.WithAttributes(
			attribute.String("output.stream", outputStreamName(w.raw.IsStderr)),
			attribute.Int("output.size_bytes", len(data)),
		))
	}
	n, err = w.bufw.Write(data)
	if err != nil {
		return n, err
	}
	if w.bufw.Buffered() == 0 {
		w.stopTimerLocked()
		return n, nil
	}
	if w.flushInterval == 0 {
		return n, w.bufw.Flush()
	}
	if w.timer == nil {
		w.startTimerLocked()
	}
	return
}

func (w *slackOutputStream) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopTimerLocked()
	if err := w.bufw.Flush(); err != nil {
		return err
	}
	return w.raw.Flush()
}

func (w *slackOutputStream) startTimerLocked() {
	w.timerSequence++
	sequence := w.timerSequence
	w.timer = time.AfterFunc(w.flushInterval, func() {
		w.flushBuffered(sequence)
	})
}

func (w *slackOutputStream) stopTimerLocked() {
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	w.timerSequence++
}

func (w *slackOutputStream) flushBuffered(sequence uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.timerSequence != sequence {
		return
	}
	w.timer = nil
	_ = w.bufw.Flush()
}

type rawWriter struct {
	span           trace.Span
	Ch             chan<- *slackOutputEvent
	ReplyConfig    *ReplyConfig
	ConversationID command.ConversationID
	MessageID      command.MessageID
	IsErrOut       bool
	IsStderr       bool
	buf            []byte
	pendingText    []byte
}

func newRawWriter(
	ch chan<- *slackOutputEvent,
	cfg *ReplyConfig,
	isErrOut bool,
	conversationID command.ConversationID,
	messageID command.MessageID,
) *rawWriter {
	return &rawWriter{
		span:           trace.SpanFromContext(context.Background()),
		Ch:             ch,
		ReplyConfig:    cfg,
		ConversationID: conversationID,
		MessageID:      messageID,
		IsErrOut:       isErrOut,
	}
}

func (w *rawWriter) emitText(text []byte, final bool) {
	if len(w.pendingText) > 0 {
		text = append(w.pendingText, text...)
	}
	end := len(text)
	if !final && end > 0 {
		start := end - 1
		for start > 0 && !utf8.RuneStart(text[start]) {
			start--
		}
		if !utf8.FullRune(text[start:]) {
			end = start
		}
	}
	w.pendingText = bytes.Clone(text[end:])
	text = text[:end]
	if len(text) == 0 {
		return
	}
	w.emitOutput(string(text), nil)
}

func (w *rawWriter) emitImage(sixelData []byte) {
	pngBytes, err := sixelToPNG(sixelData)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[WARN] sixel to PNG conversion failed: %v\n", err)
		return
	}
	w.emitOutput("", pngBytes)
}

func (w *rawWriter) emitOutput(text string, image []byte) {
	if w.span.IsRecording() {
		w.span.AddEvent("output.flush", trace.WithAttributes(
			attribute.String("output.stream", outputStreamName(w.IsStderr)),
			attribute.Int("output.size_bytes", len(text)+len(image)),
			attribute.Bool("output.error", w.IsErrOut),
		))
	}
	w.Ch <- &slackOutputEvent{
		traceContext:   w.span.SpanContext(),
		ReplyConfig:    w.ReplyConfig,
		ConversationID: w.ConversationID,
		MessageID:      w.MessageID,
		Text:           text,
		ImageData:      image,
		IsErrOut:       w.IsErrOut,
		IsStderr:       w.IsStderr,
	}
}

func (w *rawWriter) Write(data []byte) (n int, err error) {
	w.buf = append(w.buf, data...)
	w.processBuffer(false)
	return len(data), nil
}

func outputStreamName(isStderr bool) string {
	if isStderr {
		return "stderr"
	}
	return "stdout"
}

func (w *rawWriter) processBuffer(final bool) {
	dcsStart := []byte{0x1b, 'P'}
	dcsEnd := []byte{0x1b, '\\'}

	for len(w.buf) > 0 {
		start := bytes.Index(w.buf, dcsStart)
		if start == -1 {
			if final {
				w.emitText(w.buf, final)
				w.buf = w.buf[:0]
				return
			}
			if w.buf[len(w.buf)-1] == 0x1b {
				w.emitText(w.buf[:len(w.buf)-1], final)
				w.buf = w.buf[len(w.buf)-1:]
				return
			}
			w.emitText(w.buf, final)
			w.buf = w.buf[:0]
			return
		}

		if start > 0 {
			w.emitText(w.buf[:start], final)
			w.buf = w.buf[start:]
			continue
		}

		end := bytes.Index(w.buf, dcsEnd)
		if end == -1 {
			if final {
				w.buf = w.buf[:0]
			}
			return
		}

		dcsData := w.buf[:end+len(dcsEnd)]
		w.buf = w.buf[end+len(dcsEnd):]
		w.emitImage(dcsData)
	}
}

// Incomplete sixel sequences must not carry over into subsequent output.
func (w *rawWriter) Flush() error {
	w.processBuffer(true)
	w.emitText(nil, true)
	return nil
}
