package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/hnw/slack-commander/internal/command"
	"github.com/hnw/slack-commander/internal/messaging"
)

type PubSubConfig = messaging.Config // TOMLデコード対象のためexportedにする

// Duration decodes Go duration syntax from TOML strings.
type Duration time.Duration

const defaultTimeout = 2 * time.Hour

func (d *Duration) UnmarshalText(text []byte) error {
	value, err := time.ParseDuration(string(text))
	if err != nil {
		return err
	}
	*d = Duration(value)
	return nil
}

type Config struct {
	PubSubConfig
	NumWorkers          int       `toml:"num_workers"`
	Timeout             *Duration `toml:"timeout"`
	OutputFlushInterval *Duration `toml:"output_flush_interval"`
	Commands            []*RawCommandConfig
	commandConfigs      []*resolvedCommandConfig
}

type resolvedCommandConfig struct {
	command.CommandConfig
	command.MatcherConfig
	command.RunnerConfig
	ReplyConfig         messaging.ReplyConfig
	OutputFlushInterval time.Duration
	Replies             []*resolvedCommandConfig
}

type RawCommandConfig struct {
	command.RawMatcherConfig
	command.RawRunnerConfig
	RawExecutorConfig
	messaging.ReplyConfig
	messaging.RawListenerConfig
	Interaction         string    `toml:"interaction"`
	StdinChannels       []string  `toml:"stdin_channels"`
	OutputFlushInterval *Duration `toml:"output_flush_interval"`
	Replies             []*RawCommandConfig
}

// RawExecutorConfig preserves whether TOML execution settings were omitted.
type RawExecutorConfig struct {
	Timeout          *Duration `toml:"timeout"`
	StdinIdleTimeout *Duration `toml:"stdin_idle_timeout"`
	TTY              *bool     `toml:"tty"`
}

func loadConfig(path string) (*Config, error) {
	// #nosec G304 -- The local CLI caller explicitly selects the configuration file.
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = file.Close()
	}()

	cfg := &Config{NumWorkers: 1}
	if err := decodeConfig(file, cfg); err != nil {
		return nil, err
	}
	if err := resolveConfig(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

func decodeConfig(r io.Reader, cfg *Config) error {
	decoder := toml.NewDecoder(r)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(cfg); err != nil {
		return formatTOMLError(err)
	}
	return nil
}

func formatTOMLError(err error) error {
	var strictErr *toml.StrictMissingError
	if errors.As(err, &strictErr) {
		return errors.New(strictErr.String())
	}

	var decodeErr *toml.DecodeError
	if errors.As(err, &decodeErr) {
		return errors.New(decodeErr.String())
	}

	return err
}

func resolveReplyConfig(parent messaging.ReplyConfig, reply *RawCommandConfig) *messaging.ReplyConfig {
	replyConfig := &messaging.ReplyConfig{
		Username:       parent.Username,
		IconEmoji:      parent.IconEmoji,
		IconURL:        parent.IconURL,
		ReplyBroadcast: parent.ReplyBroadcast,
		OutputFormat:   parent.OutputFormat,
	}
	if reply.Username != "" {
		replyConfig.Username = reply.Username
	}
	if reply.IconEmoji != "" {
		replyConfig.IconEmoji = reply.IconEmoji
	}
	if reply.IconURL != "" {
		replyConfig.IconURL = reply.IconURL
	}
	if reply.ReplyBroadcast != nil {
		replyConfig.ReplyBroadcast = reply.ReplyBroadcast
	}
	if reply.OutputFormat != "" {
		replyConfig.OutputFormat = reply.OutputFormat
	}
	return replyConfig
}

func buildCommandSet(configs []*resolvedCommandConfig, factory command.RunnerFactory, newOutput func(messaging.ReplyConfig, time.Duration) command.CommandOutput) *command.CommandSet {
	commands := make([]*command.Command, 0, len(configs))
	for _, config := range configs {
		commands = append(commands, buildCommand(config, factory, newOutput))
	}
	return command.NewCommandSet(commands)
}

func buildCommand(config *resolvedCommandConfig, factory command.RunnerFactory, newOutput func(messaging.ReplyConfig, time.Duration) command.CommandOutput) *command.Command {
	replies := buildCommandSet(config.Replies, factory, newOutput)
	return command.NewCommand(config.CommandConfig, command.NewMatcher(config.MatcherConfig), factory(config.RunnerConfig), replies, newOutput(config.ReplyConfig, config.OutputFlushInterval))
}

func resolveOutputFlushInterval(value *Duration, inherited time.Duration) time.Duration {
	if value != nil {
		return time.Duration(*value)
	}
	return inherited
}

func resolveCommandConfig(raw *RawCommandConfig, inheritedReplyConfig messaging.ReplyConfig, inheritedExecutorConfig command.ExecutorConfig, inheritedOutputFlushInterval time.Duration, commandNumber int) (*resolvedCommandConfig, error) {
	target := fmt.Sprintf("command keyword '%s'", raw.Keyword)
	if strings.TrimSpace(raw.Keyword) == "" {
		target = fmt.Sprintf("command #%d", commandNumber)
	}
	if validationErr := validateReplyConfig(&raw.ReplyConfig); validationErr != nil {
		return nil, fmt.Errorf("%s: %w", target, validationErr)
	}
	interaction, err := normalizeInteraction(raw.Interaction)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", target, err)
	}
	if raw.StdinChannels != nil && interaction != command.InteractionStdin {
		return nil, fmt.Errorf("%s: stdin_channels requires interaction = \"stdin\"", target)
	}
	matcherConfig := command.MatcherConfig{RawMatcherConfig: raw.RawMatcherConfig}
	runnerConfig := command.RunnerConfig{RawRunnerConfig: raw.RawRunnerConfig}
	if _, err := normalizeRunner(&runnerConfig); err != nil {
		return nil, fmt.Errorf("%s: %w", target, err)
	}
	parserConfig, bodyMode, executorConfig := resolveInteraction(interaction, resolveExecutorConfig(inheritedExecutorConfig, raw.RawExecutorConfig))
	matcherConfig.InputBodyMode = bodyMode
	outputFlushInterval := resolveOutputFlushInterval(raw.OutputFlushInterval, inheritedOutputFlushInterval)
	if err := validateCommandDefinition(matcherConfig, runnerConfig, executorConfig, outputFlushInterval); err != nil {
		return nil, fmt.Errorf("%s: %w", target, err)
	}
	if runnerConfig.Runner == command.RunnerHTTP && interaction == command.InteractionStdin {
		return nil, fmt.Errorf("%s: http runner does not support interaction %q; use %q or %q", target, command.InteractionStdin, command.InteractionOneshot, command.InteractionCommand)
	}
	config := &resolvedCommandConfig{MatcherConfig: matcherConfig, RunnerConfig: runnerConfig, CommandConfig: command.CommandConfig{ParserConfig: parserConfig, ExecutorConfig: executorConfig, Dispatch: commandDispatch(runnerConfig.Runner)}, OutputFlushInterval: outputFlushInterval, ReplyConfig: *resolveReplyConfig(inheritedReplyConfig, raw)}
	configuredReplies := make([]*resolvedCommandConfig, 0, len(raw.Replies))
	for i, reply := range raw.Replies {
		resolved, err := resolveReplyCommandConfig(config, reply, i+1)
		if err != nil {
			return nil, err
		}
		configuredReplies = append(configuredReplies, resolved)
	}
	switch interaction {
	case command.InteractionCommand:
		config.Replies = configuredReplies
	case command.InteractionStdin:
		config.Replies = []*resolvedCommandConfig{{
			MatcherConfig: command.MatcherConfig{RawMatcherConfig: command.RawMatcherConfig{Keyword: "*"}, InputBodyMode: command.InputBodyRawStdin},
			RunnerConfig:  command.RunnerConfig{RawRunnerConfig: command.RawRunnerConfig{Runner: command.RunnerStdinReply}},
			CommandConfig: command.CommandConfig{
				ExecutorConfig: executorConfig,
				Dispatch:       command.DispatchRunner,
			}, ReplyConfig: config.ReplyConfig, OutputFlushInterval: config.OutputFlushInterval,
		}}
	}
	return config, nil
}

func resolveReplyCommandConfig(parent *resolvedCommandConfig, raw *RawCommandConfig, replyNumber int) (*resolvedCommandConfig, error) {
	target := fmt.Sprintf("reply keyword '%s'", raw.Keyword)
	if strings.TrimSpace(raw.Keyword) == "" {
		target = fmt.Sprintf("reply #%d of command keyword '%s'", replyNumber, parent.Keyword)
	}
	if raw.StdinChannels != nil {
		return nil, fmt.Errorf("%s: stdin_channels is not allowed on reply commands", target)
	}
	if raw.Interaction != "" {
		return nil, fmt.Errorf("%s: interaction is not allowed on reply commands", target)
	}
	if len(raw.Replies) > 0 {
		return nil, fmt.Errorf("%s: nested replies are not supported", target)
	}
	matcherConfig := command.MatcherConfig{RawMatcherConfig: raw.RawMatcherConfig}
	runnerConfig := command.RunnerConfig{RawRunnerConfig: raw.RawRunnerConfig}
	if runnerConfig.Runner == "" {
		runnerConfig.Runner = parent.Runner
	}
	if _, err := normalizeRunner(&runnerConfig); err != nil {
		return nil, fmt.Errorf("%s: %w", target, err)
	}
	matcherConfig.InputBodyMode = parent.InputBodyMode
	executorConfig := resolveExecutorConfig(parent.ExecutorConfig, raw.RawExecutorConfig)
	outputFlushInterval := resolveOutputFlushInterval(raw.OutputFlushInterval, parent.OutputFlushInterval)
	resolvedReplyConfig := resolveReplyConfig(parent.ReplyConfig, raw)
	if err := validateReplyConfig(resolvedReplyConfig); err != nil {
		return nil, fmt.Errorf("%s: %w", target, err)
	}
	if err := validateCommandDefinition(matcherConfig, runnerConfig, executorConfig, outputFlushInterval); err != nil {
		return nil, fmt.Errorf("%s: %w", target, err)
	}
	return &resolvedCommandConfig{MatcherConfig: matcherConfig, RunnerConfig: runnerConfig, CommandConfig: command.CommandConfig{ParserConfig: command.ParserConfig{AllowInChain: false}, ExecutorConfig: executorConfig, Dispatch: commandDispatch(runnerConfig.Runner)}, OutputFlushInterval: outputFlushInterval, ReplyConfig: *resolvedReplyConfig}, nil
}

func commandDispatch(runner string) command.DispatchMode {
	if runner == command.RunnerHTTP {
		return command.DispatchExecutor
	}
	return command.DispatchQueue
}

func resolveExecutorConfig(base command.ExecutorConfig, raw RawExecutorConfig) command.ExecutorConfig {
	if raw.Timeout != nil {
		base.Timeout = time.Duration(*raw.Timeout)
	}
	if raw.StdinIdleTimeout != nil {
		base.StdinIdleTimeout = time.Duration(*raw.StdinIdleTimeout)
	}
	if raw.TTY != nil {
		base.TTY = *raw.TTY
	}
	return base
}

func resolveInteraction(interaction string, executorConfig command.ExecutorConfig) (command.ParserConfig, command.InputBodyMode, command.ExecutorConfig) {
	parserConfig := command.ParserConfig{}
	switch interaction {
	case command.InteractionStdin:
		parserConfig.AllowInChain = true
		executorConfig.InteractiveStdin = true
		return parserConfig, command.InputBodyStdin, executorConfig
	case command.InteractionCommand:
		parserConfig.AllowInChain = false
		executorConfig.InteractiveStdin = false
		return parserConfig, command.InputBodyArgument, executorConfig
	default:
		parserConfig.AllowInChain = true
		executorConfig.InteractiveStdin = false
		return parserConfig, command.InputBodyStdin, executorConfig
	}
}

func resolveConfig(cfg *Config) error {
	var validationErrors []error
	executorConfig := resolveExecutorConfig(command.ExecutorConfig{Timeout: defaultTimeout}, RawExecutorConfig{Timeout: cfg.Timeout})
	if err := validateExecutorDurations(executorConfig); err != nil {
		validationErrors = append(validationErrors, err)
	}
	if strings.TrimSpace(cfg.SlackBotToken) == "" {
		validationErrors = append(validationErrors, errors.New("slack_bot_token is required"))
	}
	if strings.TrimSpace(cfg.SlackAppToken) == "" {
		validationErrors = append(validationErrors, errors.New("slack_app_token is required"))
	}
	if cfg.NumWorkers < 1 {
		validationErrors = append(validationErrors, fmt.Errorf("num_workers must be >= 1 (got %d)", cfg.NumWorkers))
	}
	if err := validateReplyConfig(&cfg.ReplyConfig); err != nil {
		validationErrors = append(validationErrors, err)
	}
	outputFlushInterval := resolveOutputFlushInterval(
		cfg.OutputFlushInterval,
		messaging.DefaultOutputFlushInterval,
	)
	if outputFlushInterval < 0 {
		validationErrors = append(validationErrors, errors.New("output_flush_interval must be >= 0"))
	}
	if err := validateOpenAccess(cfg); err != nil {
		validationErrors = append(validationErrors, err)
	}
	if slices.Contains(cfg.AllowedUserIDs, "USLACKBOT") {
		validationErrors = append(validationErrors, errors.New("USLACKBOT cannot be used in allowed_user_ids; use accept_reminder for Slack Reminder messages"))
	}
	if len(validationErrors) > 0 {
		return formatValidationErrors(validationErrors)
	}

	cfg.commandConfigs = make([]*resolvedCommandConfig, 0, len(cfg.Commands))
	cfg.ListenerConfigs = make([]messaging.ListenerConfig, 0)
	listenerDefaults := messaging.RawListenerConfig{AllowedUserIDs: cfg.AllowedUserIDs, AllowedChannelIDs: cfg.AllowedChannelIDs}
	nextCommandIndex := 0
	for i, c := range cfg.Commands {
		resolved, err := resolveCommandConfig(c, cfg.ReplyConfig, executorConfig, outputFlushInterval, i+1)
		if err != nil {
			validationErrors = append(validationErrors, err)
			continue
		}
		var listeners []messaging.ListenerConfig
		next, err := assignCommandIndexes(c, resolved, listenerDefaults, nextCommandIndex, &listeners)
		if err != nil {
			validationErrors = append(validationErrors, err)
			continue
		}
		nextCommandIndex = next
		cfg.ListenerConfigs = append(cfg.ListenerConfigs, listeners...)
		cfg.commandConfigs = append(cfg.commandConfigs, resolved)
	}
	return formatValidationErrors(validationErrors)
}

func formatValidationErrors(validationErrors []error) error {
	if len(validationErrors) == 0 {
		return nil
	}
	for i, err := range validationErrors {
		validationErrors[i] = fmt.Errorf("  - %w", err)
	}
	return fmt.Errorf("invalid configuration:\n%w", errors.Join(validationErrors...))
}

func assignCommandIndexes(raw *RawCommandConfig, resolved *resolvedCommandConfig, inherited messaging.RawListenerConfig, next int, flat *[]messaging.ListenerConfig) (int, error) {
	resolved.Index = next
	listenerConfig, err := resolveListenerConfig(raw.RawListenerConfig, inherited)
	if err != nil {
		return next, fmt.Errorf("command keyword '%s': %w", raw.Keyword, err)
	}
	*flat = append(*flat, messaging.ListenerConfig{CommandIndex: next, RawListenerConfig: listenerConfig})
	next++

	resolvedReplyACLs := make([]messaging.RawListenerConfig, len(raw.Replies))
	for i, rawReply := range raw.Replies {
		resolvedReplyACLs[i], err = resolveListenerConfig(rawReply.RawListenerConfig, listenerConfig)
		if err != nil {
			return next, fmt.Errorf("reply keyword '%s': %w", rawReply.Keyword, err)
		}
	}
	for i, reply := range resolved.Replies {
		replyACL := listenerConfig
		if resolved.InteractiveStdin {
			replyACL.AllowedUserIDs = append([]string(nil), listenerConfig.AllowedUserIDs...)
			replyACL.AllowedChannelIDs = append([]string(nil), listenerConfig.AllowedChannelIDs...)
		} else {
			replyACL = resolvedReplyACLs[i]
		}
		reply.Index = next
		*flat = append(*flat, messaging.ListenerConfig{CommandIndex: next, IsReply: true, RawListenerConfig: replyACL, StdinChannels: raw.StdinChannels})
		next++
	}
	return next, nil
}

func resolveListenerConfig(raw, inherited messaging.RawListenerConfig) (messaging.RawListenerConfig, error) {
	resolved := messaging.RawListenerConfig{AcceptReminder: raw.AcceptReminder}
	var err error
	resolved.AllowedUserIDs, err = resolveAllowedIDs(raw.AllowedUserIDs, inherited.AllowedUserIDs, "allowed_user_ids")
	if err != nil {
		return messaging.RawListenerConfig{}, err
	}
	resolved.AllowedChannelIDs, err = resolveAllowedIDs(raw.AllowedChannelIDs, inherited.AllowedChannelIDs, "allowed_channel_ids")
	if err != nil {
		return messaging.RawListenerConfig{}, err
	}
	return resolved, nil
}

func resolveAllowedIDs(value []string, inherited []string, name string) ([]string, error) {
	if len(value) == 0 {
		return inherited, nil
	}
	resolved := append([]string(nil), value...)
	if len(inherited) == 0 {
		return resolved, nil
	}
	for _, id := range resolved {
		if !slices.Contains(inherited, id) {
			return nil, fmt.Errorf("%s value %q is not allowed by its parent", name, id)
		}
	}
	return resolved, nil
}

func validateOpenAccess(cfg *Config) error {
	if len(cfg.AllowedUserIDs) == 0 && len(cfg.AllowedChannelIDs) == 0 && !cfg.AllowUnsafeOpenAccess {
		return openAccessError()
	}
	return nil
}

func openAccessError() error {
	return errors.New(
		"open access is disabled by default: set allowed_user_ids and/or allowed_channel_ids, " +
			"or set allow_unsafe_open_access=true to keep old behavior",
	)
}

func validateReplyConfig(cfg *messaging.ReplyConfig) error {
	switch cfg.OutputFormat {
	case "", messaging.OutputFormatPlain, messaging.OutputFormatMonospaced, messaging.OutputFormatMarkdown:
		return nil
	default:
		return fmt.Errorf("unknown output_format %q; valid values are %q, %q, and %q", cfg.OutputFormat, messaging.OutputFormatPlain, messaging.OutputFormatMonospaced, messaging.OutputFormatMarkdown)
	}
}

func validateCommandDefinition(matcher command.MatcherConfig, runnerConfig command.RunnerConfig, executorConfig command.ExecutorConfig, outputFlushInterval time.Duration) error {
	if strings.TrimSpace(matcher.Keyword) == "" {
		return errors.New("keyword is required")
	}
	if err := validateKeywordWildcards(matcher.Keyword); err != nil {
		return err
	}
	if err := validateExecutorDurations(executorConfig); err != nil {
		return err
	}
	if outputFlushInterval < 0 {
		return errors.New("output_flush_interval must be >= 0")
	}
	runner := runnerConfig.Runner
	if err := validateTTY(executorConfig); err != nil {
		return err
	}
	if executorConfig.TTY && runner == command.RunnerHTTP {
		return errors.New("tty is not supported for http runner")
	}
	if runner != command.RunnerHTTP {
		if strings.TrimSpace(runnerConfig.Command) == "" {
			return errors.New("command is required")
		}
		if strings.HasPrefix(runnerConfig.Command, "*") {
			return fmt.Errorf("command field must not start with '*': %s", runnerConfig.Command)
		}
		return nil
	}
	if strings.TrimSpace(runnerConfig.URL) == "" {
		return errors.New("url is required for http runner")
	}
	if executorConfig.StdinIdleTimeout > 0 {
		return errors.New("stdin_idle_timeout is not supported for http runner")
	}
	return nil
}

func validateExecutorDurations(config command.ExecutorConfig) error {
	if config.Timeout < 0 {
		return errors.New("timeout must be >= 0")
	}
	if config.Timeout > 0 && config.Timeout < time.Millisecond {
		return errors.New("timeout must be 0 or at least 1ms")
	}
	if config.StdinIdleTimeout < 0 {
		return errors.New("stdin_idle_timeout must be >= 0")
	}
	if config.StdinIdleTimeout > 0 && config.StdinIdleTimeout < time.Millisecond {
		return errors.New("stdin_idle_timeout must be 0 or at least 1ms")
	}
	return nil
}

func validateKeywordWildcards(keyword string) error {
	wildcards := 0
	for _, token := range strings.Fields(keyword) {
		if token == "*" {
			wildcards++
		}
	}
	if wildcards > 1 {
		return errors.New("keyword must not contain more than one wildcard")
	}
	return nil
}

func validateTTY(c command.ExecutorConfig) error {
	if c.TTY && c.StdinIdleTimeout > 0 {
		return errors.New("tty cannot be used with stdin_idle_timeout")
	}
	return nil
}

func normalizeRunner(c *command.RunnerConfig) (string, error) {
	runner := strings.ToLower(strings.TrimSpace(c.Runner))
	if runner == "" {
		runner = command.RunnerExec
	}
	switch runner {
	case command.RunnerExec, command.RunnerCompose, command.RunnerHTTP:
		c.Runner = runner
	default:
		return "", fmt.Errorf("unknown runner %q; valid values are %q, %q, and %q", c.Runner, command.RunnerExec, command.RunnerCompose, command.RunnerHTTP)
	}
	if runner == command.RunnerHTTP {
		c.Method = strings.ToUpper(strings.TrimSpace(c.Method))
		if c.Method == "" {
			c.Method = "POST"
		}
	}
	return runner, nil
}

func normalizeInteraction(value string) (string, error) {
	switch value {
	case "", command.InteractionOneshot:
		return command.InteractionOneshot, nil
	case command.InteractionStdin, command.InteractionCommand:
		return value, nil
	default:
		return "", fmt.Errorf("unknown interaction %q; valid values are %q, %q, and %q", value, command.InteractionOneshot, command.InteractionStdin, command.InteractionCommand)
	}
}
