package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/cortexgo/cortexgo/internal/agent"
	"github.com/cortexgo/cortexgo/internal/dotenv"
	"github.com/cortexgo/cortexgo/internal/knowledge"
	"github.com/cortexgo/cortexgo/internal/memory"
	"github.com/cortexgo/cortexgo/internal/provider"
	"github.com/cortexgo/cortexgo/internal/tool"
)

func main() {
	if err := dotenv.Load(); err != nil {
		log.Fatal(err)
	}
	// The first SIGINT/SIGTERM cancels in-flight requests and ends the REPL;
	// stop restores default handling so a second signal still kills.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Getenv, os.Stdin, os.Stdout, os.Stderr)
	stop()
	if err != nil {
		log.Fatal(err)
	}
}

// config holds the parsed command-line flags.
type config struct {
	providerName   string
	baseURL        string
	apiKey         string
	modelName      string
	sessionID      string
	maxRetries     int
	retryBackoff   time.Duration
	requestTimeout time.Duration
	stream         bool
	showUsage      bool
	enableTools    bool
	embeddingModel string
	knowledgeFile  string
	knowledgeQuery string
	knowledgeEval  string
	evaluationK    int
	knowledgeIndex string
	memoryFile     string
}

func parseConfig(args []string, getenv func(string) string, output io.Writer) (config, error) {
	var cfg config
	flags := flag.NewFlagSet("cortexgo", flag.ContinueOnError)
	flags.SetOutput(output)
	flags.StringVar(&cfg.providerName, "provider", envDefault(getenv, "CORTEXGO_PROVIDER", "echo"), "model provider: echo, openai, or deepseek")
	flags.StringVar(&cfg.baseURL, "base-url", getenv("CORTEXGO_BASE_URL"), "OpenAI-compatible API base URL")
	flags.StringVar(&cfg.modelName, "model", envDefault(getenv, "CORTEXGO_MODEL", ""), "model name")
	flags.StringVar(&cfg.sessionID, "session", envDefault(getenv, "CORTEXGO_SESSION_ID", "default"), "session ID")
	flags.IntVar(&cfg.maxRetries, "retries", envInt(getenv, "CORTEXGO_MAX_RETRIES", 2), "maximum retry attempts")
	flags.DurationVar(&cfg.retryBackoff, "retry-backoff", envDuration(getenv, "CORTEXGO_RETRY_BACKOFF", 100*time.Millisecond), "base delay between retries")
	flags.DurationVar(&cfg.requestTimeout, "timeout", envDuration(getenv, "CORTEXGO_TIMEOUT", 120*time.Second), "request timeout")
	flags.BoolVar(&cfg.stream, "stream", true, "stream output when the provider supports it")
	flags.BoolVar(&cfg.showUsage, "show-usage", envBool(getenv, "CORTEXGO_SHOW_USAGE", false), "print model and token usage after each response")
	flags.BoolVar(&cfg.enableTools, "tools", envBool(getenv, "CORTEXGO_TOOLS", true), "enable the built-in tool registry")
	flags.StringVar(&cfg.embeddingModel, "embedding-model", envDefault(getenv, "CORTEXGO_EMBEDDING_MODEL", ""), "embedding model for knowledge commands")
	flags.StringVar(&cfg.knowledgeFile, "knowledge-file", "", "ingest a text file into an in-memory knowledge index")
	flags.StringVar(&cfg.knowledgeQuery, "knowledge-query", "", "query the ingested knowledge file and exit")
	flags.StringVar(&cfg.knowledgeEval, "knowledge-eval", "", "evaluate the knowledge index with a JSON or JSONL relevance set")
	flags.IntVar(&cfg.evaluationK, "eval-k", envInt(getenv, "CORTEXGO_EVAL_K", 5), "retrieval cutoff used by knowledge evaluation")
	flags.StringVar(&cfg.knowledgeIndex, "knowledge-index", envDefault(getenv, "CORTEXGO_KNOWLEDGE_INDEX", ".cortexgo-knowledge.json"), "persistent knowledge index path")
	flags.StringVar(&cfg.memoryFile, "memory-file", envDefault(getenv, "CORTEXGO_MEMORY_FILE", ""), "persist conversation memory to a JSON file")
	if err := flags.Parse(args); err != nil {
		return config{}, err
	}
	cfg.apiKey = getenv("CORTEXGO_API_KEY")
	return cfg, nil
}

func (c config) openAI() provider.OpenAICompatible {
	return provider.OpenAICompatible{
		BaseURL:        c.baseURL,
		APIKey:         c.apiKey,
		Model:          c.modelName,
		EmbeddingModel: c.embeddingModel,
		MaxRetries:     c.maxRetries,
		RetryBackoff:   c.retryBackoff,
		RequestTimeout: c.requestTimeout,
		Logger:         log.Default(),
	}
}

// run executes the CLI: one-shot knowledge commands or an interactive chat
// REPL reading from stdin. It returns nil on /exit, EOF or cancellation.
func run(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer) error {
	cfg, err := parseConfig(args, getenv, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}

	chatSettings := cfg.openAI()
	chatSettings.EmbeddingModel = ""
	chatModel, err := newModel(cfg.providerName, chatSettings)
	if err != nil {
		return err
	}
	registry := tool.NewRegistry()
	if cfg.enableTools {
		if err := registry.Register(tool.CurrentTime()); err != nil {
			return err
		}
	}
	if cfg.knowledgeFile != "" || cfg.knowledgeQuery != "" || cfg.knowledgeEval != "" {
		done, err := runKnowledge(ctx, cfg, registry, stdout)
		if err != nil || done {
			return err
		}
	}
	var store memory.Store = memory.NewInMemory()
	if cfg.memoryFile != "" {
		fileStore, err := memory.OpenFileStore(cfg.memoryFile)
		if err != nil {
			return err
		}
		store = fileStore
	}
	a := agent.New(chatModel, store, agent.WithTools(registry))
	return chatLoop(ctx, cfg, a, stdin, stdout, stderr)
}

// runKnowledge handles the knowledge flags. done reports that a one-shot
// command (query or evaluation) ran and the CLI should exit.
func runKnowledge(ctx context.Context, cfg config, registry *tool.Registry, stdout io.Writer) (done bool, err error) {
	if cfg.providerName != "openai" {
		return false, errors.New("knowledge commands require -provider=openai")
	}
	index, err := knowledge.NewPersistentHybridIndex(cfg.knowledgeIndex, cfg.openAI(), 0.5)
	if err != nil {
		return false, err
	}
	if cfg.knowledgeFile != "" {
		document, err := (knowledge.FileLoader{}).Load(cfg.knowledgeFile)
		if err != nil {
			return false, err
		}
		if err := index.Add(ctx, document); err != nil {
			return false, err
		}
	}
	if strings.TrimSpace(cfg.knowledgeQuery) != "" {
		results, err := index.Search(ctx, cfg.knowledgeQuery, 5)
		if err != nil {
			return false, err
		}
		for _, result := range results {
			fmt.Fprintf(stdout, "[%s source=%s page=%d chunk=%d score=%.3f] %s\n",
				result.Citation.ID, result.Citation.Source, result.Citation.Page,
				result.Citation.ChunkOrdinal, result.Score, result.Chunk.Text)
		}
		return true, nil
	}
	if strings.TrimSpace(cfg.knowledgeEval) != "" {
		cases, err := knowledge.LoadEvaluationSet(cfg.knowledgeEval)
		if err != nil {
			return false, err
		}
		report, err := knowledge.Evaluate(ctx, index, cases, cfg.evaluationK)
		if err != nil {
			return false, err
		}
		encoded, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return false, err
		}
		fmt.Fprintln(stdout, string(encoded))
		return true, nil
	}
	if cfg.enableTools {
		if err := registry.Register(knowledge.SearchTool(index)); err != nil {
			return false, err
		}
	}
	return false, nil
}

type chatter interface {
	ChatWithResult(context.Context, string, string) (agent.ChatResult, error)
	ChatStreamWithResult(context.Context, string, string, func(string) error) (agent.ChatResult, error)
}

func chatLoop(ctx context.Context, cfg config, a chatter, stdin io.Reader, stdout, stderr io.Writer) error {
	lines, scanErr := scanLines(ctx, stdin)
	fmt.Fprintf(stderr, "CortexGo provider=%s session=%s\n", cfg.providerName, cfg.sessionID)
	fmt.Fprintln(stderr, "输入内容开始对话，/exit 退出。")
	for {
		fmt.Fprint(stderr, "you> ")
		var line string
		var ok bool
		select {
		case <-ctx.Done():
			fmt.Fprintln(stderr)
			return nil
		case line, ok = <-lines:
		}
		if !ok {
			return <-scanErr
		}
		input := strings.TrimSpace(line)
		if input == "" {
			continue
		}
		if input == "/exit" || input == "/quit" {
			return nil
		}

		var result agent.ChatResult
		var err error
		if cfg.stream {
			fmt.Fprint(stderr, "agent> ")
			result, err = a.ChatStreamWithResult(ctx, cfg.sessionID, input, func(delta string) error {
				_, writeErr := fmt.Fprint(stdout, delta)
				return writeErr
			})
			fmt.Fprintln(stdout)
		} else {
			result, err = a.ChatWithResult(ctx, cfg.sessionID, input)
			fmt.Fprintln(stdout, result.Content)
		}
		if err != nil {
			if ctx.Err() != nil {
				// Interrupted by a shutdown signal while a request was running.
				return nil
			}
			return err
		}
		if cfg.showUsage {
			printUsage(stderr, result)
		}
	}
}

// scanLines reads stdin on its own goroutine so the REPL can stop on ctx
// cancellation while blocked waiting for input. The error channel receives the
// scanner error (or nil) after lines is closed.
func scanLines(ctx context.Context, stdin io.Reader) (<-chan string, <-chan error) {
	lines := make(chan string)
	errs := make(chan error, 1)
	go func() {
		defer close(errs)
		defer close(lines)
		scanner := bufio.NewScanner(stdin)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			select {
			case lines <- scanner.Text():
			case <-ctx.Done():
				return
			}
		}
		errs <- scanner.Err()
	}()
	return lines, errs
}

func printUsage(w io.Writer, result agent.ChatResult) {
	fmt.Fprintf(w, "usage model=%s finish=%s prompt=%d completion=%d total=%d\n",
		result.Model,
		result.FinishReason,
		result.Usage.PromptTokens,
		result.Usage.CompletionTokens,
		result.Usage.TotalTokens,
	)
}

func newModel(name string, openAI provider.OpenAICompatible) (provider.ChatModel, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "echo":
		return provider.Echo{}, nil
	case "openai":
		if openAI.BaseURL == "" || openAI.Model == "" {
			return nil, fmt.Errorf("openai provider requires CORTEXGO_BASE_URL and CORTEXGO_MODEL")
		}
		return openAI, nil
	case "deepseek":
		if openAI.APIKey == "" {
			return nil, fmt.Errorf("deepseek provider requires CORTEXGO_API_KEY")
		}
		compatible := provider.NewDeepSeek(openAI.APIKey, openAI.Model)
		compatible.MaxRetries = openAI.MaxRetries
		compatible.RetryBackoff = openAI.RetryBackoff
		compatible.RequestTimeout = openAI.RequestTimeout
		compatible.Logger = openAI.Logger
		return compatible, nil
	default:
		return nil, fmt.Errorf("unsupported provider: %s", name)
	}
}

func envDefault(getenv func(string) string, key, fallback string) string {
	if value := strings.TrimSpace(getenv(key)); value != "" {
		return value
	}
	return fallback
}

func envInt(getenv func(string) string, key string, fallback int) int {
	value := strings.TrimSpace(getenv(key))
	if value == "" {
		return fallback
	}
	number, err := strconv.Atoi(value)
	if err != nil || number < 0 {
		return fallback
	}
	return number
}

func envDuration(getenv func(string) string, key string, fallback time.Duration) time.Duration {
	value := strings.TrimSpace(getenv(key))
	if value == "" {
		return fallback
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration <= 0 {
		return fallback
	}
	return duration
}

func envBool(getenv func(string) string, key string, fallback bool) bool {
	switch strings.ToLower(strings.TrimSpace(getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}
