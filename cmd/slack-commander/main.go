// Package main is the entry point for slack-commander.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/socketmode"

	"github.com/hnw/slack-commander/internal/command"
	"github.com/hnw/slack-commander/internal/messaging"
)

var version = "dev"

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	flags := flag.NewFlagSet("slack-commander", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	quiet := flags.Bool("q", false, "Quiet mode")
	configFile := flags.String("config-file", "config.toml", "Specify configuration file")
	verbose := flags.Bool("v", false, "Verbose mode")
	debug := flags.Bool("debug", false, "Debug mode") // slack-go/slackのdebug mode
	checkConfig := flags.Bool("check-config", false, "Validate the configuration file and exit")
	showVersion := flags.Bool("version", false, "Print version and exit")
	err := flags.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		return 2
	}
	if *showVersion {
		fmt.Printf("slack-commander %s\n", version)
		return 0
	}

	cfg, err := loadConfig(*configFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if *checkConfig {
		return 0
	}

	var level slog.LevelVar
	level.Set(slog.LevelWarn)
	if *verbose {
		level.Set(slog.LevelInfo)
	}
	if *debug {
		level.Set(slog.LevelDebug)
	}
	if *quiet {
		level.Set(slog.LevelError)
	}

	handler := slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: &level,
	})
	logger := slog.New(handler)
	stdLogger := slog.NewLogLogger(handler, slog.LevelDebug)

	stdinStore := &command.StdinStore{}
	runnerFactory := newRunnerFactory()

	api := slack.New(
		cfg.SlackBotToken,
		slack.OptionDebug(*debug),
		slack.OptionLog(stdLogger),
		slack.OptionAppLevelToken(cfg.SlackAppToken),
	)
	smc := socketmode.New(
		api,
		socketmode.OptionDebug(*debug),
		socketmode.OptionLog(stdLogger),
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	defer startTracing(ctx, logger)()

	// チャンネルの容量を大きめに取る。本来cfg.NumWorkersで問題ないはずだが、
	// ack返せない問題への暫定対処。
	commandQueue := make(chan *command.CommandInput, 50)
	output := messaging.NewSlackOutput(cfg.NumWorkers)
	commands := buildCommandSet(cfg.commandConfigs, runnerFactory, output.NewCommandOutput)
	conversationLocks := &command.ConversationLocks{}
	executor := command.NewExecutor()
	dispatcher := command.NewCommandDispatcher(ctx, executor, stdinStore, conversationLocks, func(input *command.CommandInput) bool {
		select {
		case commandQueue <- input:
			return true
		default:
			return false
		}
	})
	router := command.NewConversationRouter(
		stdinStore,
		commands,
		messaging.SlackRootInputResolver(smc, cfg.PubSubConfig),
		dispatcher,
		4096,
	)
	var executorWG sync.WaitGroup
	startWorkers(ctx, cfg.NumWorkers, commandQueue, stdinStore, conversationLocks, executor, &executorWG)
	var writerWG sync.WaitGroup
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		output.Run(ctx, smc)
	}()
	var listenerWG sync.WaitGroup
	var listenerErr error
	listenerWG.Add(1)
	go func() {
		defer listenerWG.Done()
		listenerErr = messaging.SlackListener(
			ctx,
			smc,
			cfg.PubSubConfig,
			router,
		)
		if listenerErr != nil {
			stop()
		}
	}()

	exitCode := 0
	if err := smc.RunContext(ctx); !errors.Is(err, context.Canceled) {
		logger.Error("Socket Mode error", "error", err)
		exitCode = 1
	}
	stop()
	listenerWG.Wait()
	if listenerErr != nil {
		logger.Error("Slack listener error", "error", listenerErr)
		exitCode = 1
	}
	dispatcher.Close()
	close(commandQueue)
	executorWG.Wait()
	dispatcher.Wait()
	output.Close()
	writerWG.Wait()
	return exitCode
}

func newRunnerFactory() command.RunnerFactory {
	return func(config command.RunnerConfig) command.CommandRunner {
		if config.Runner == command.RunnerStdinReply {
			return command.NewStdinReplyRunner()
		}
		if config.Runner == command.RunnerCompose {
			return command.NewComposeRunner(config, "")
		}
		if config.Runner == command.RunnerHTTP {
			return command.NewHTTPRunner(config)
		}
		return command.NewExecRunner(config)
	}
}

func startWorkers(
	ctx context.Context,
	workers int,
	inputs <-chan *command.CommandInput,
	stdinStore *command.StdinStore,
	conversationLocks *command.ConversationLocks,
	executor *command.Executor,
	wg *sync.WaitGroup,
) {
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case input, ok := <-inputs:
					if !ok {
						return
					}
					func() {
						unlock := conversationLocks.Lock(input.ConversationID)
						defer unlock()
						executor.Execute(ctx, input, stdinStore.Lifecycle(input.ConversationID))
					}()
				}
			}
		}()
	}
}
