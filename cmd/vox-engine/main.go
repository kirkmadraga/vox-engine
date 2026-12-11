// Command vox-engine is the entry point: load config, build the Discord client,
// register handlers, and run until interrupted.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/disgoorg/disgo"
	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/gateway"
	disgovoice "github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"

	"github.com/kirkmadraga/vox-engine/internal/access"

	audiocache "github.com/kirkmadraga/vox-engine/internal/cache"
	"github.com/kirkmadraga/vox-engine/internal/commands"
	"github.com/kirkmadraga/vox-engine/internal/config"
	"github.com/kirkmadraga/vox-engine/internal/discordio"
	"github.com/kirkmadraga/vox-engine/internal/llm"
	"github.com/kirkmadraga/vox-engine/internal/mediafile"
	"github.com/kirkmadraga/vox-engine/internal/queue"
	"github.com/kirkmadraga/vox-engine/internal/remind"
	"github.com/kirkmadraga/vox-engine/internal/router"
	"github.com/kirkmadraga/vox-engine/internal/spotify"
	"github.com/kirkmadraga/vox-engine/internal/store"
	"github.com/kirkmadraga/vox-engine/internal/version"
	"github.com/kirkmadraga/vox-engine/internal/voice"
	"github.com/kirkmadraga/vox-engine/internal/ytdlp"
)

func main() {
	configPath := flag.String("config", "config.yaml", "path to config.yaml")
	envPath := flag.String("env", ".env", "path to .env (optional; environment variables take precedence)")
	debug := flag.Bool("debug", false, "log why messages are ignored (never logs message content)")
	checkConfig := flag.Bool("check-config", false, "load .env and config.yaml, report whether they're valid, and exit")
	flag.Parse()

	if *checkConfig {
		if _, err := loadConfig(*configPath, *envPath); err != nil {
			fmt.Fprintln(os.Stderr, "config error:", err)
			os.Exit(1)
		}
		fmt.Println("config OK")
		return
	}

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
	// disgo stays at info even with -debug; its debug output is gateway noise.
	libLogger := slog.New(slog.NewTextHandler(os.Stdout, nil)).With("lib", "disgo")

	// os.Interrupt covers Ctrl+C on Windows; SIGTERM covers systemd on Linux.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, logger, libLogger, *configPath, *envPath); err != nil {
		logger.Error("fatal", "err", err)
		stop()
		var stopped *discordio.GatewayStop
		if errors.As(err, &stopped) {
			os.Exit(exitNoRestart)
		}
		os.Exit(1)
	}
}

// exitNoRestart is the exit status when starting again unchanged would only
// fail again, or log in to Discord over and over. The systemd unit's
// RestartPreventExitStatus=78 leaves the bot stopped.
const exitNoRestart = 78

// loadConfig loads .env (into the environment) and config.yaml, as startup does.
func loadConfig(configPath, envPath string) (config.Config, error) {
	if err := config.LoadDotEnv(envPath); err != nil {
		return config.Config{}, err
	}
	return config.Load(configPath, os.Getenv)
}

// intents are the gateway intents the bot asks for.
func intents(cfg config.Config) []gateway.Intents {
	in := []gateway.Intents{
		gateway.IntentGuilds,
		gateway.IntentGuildMessages,
		gateway.IntentGuildVoiceStates, // voice connections, and finding the caller's channel
	}
	if cfg.DiscordMessageContent {
		in = append(in, gateway.IntentMessageContent) // privileged: read replied-to messages for ask
	}
	return in
}

// run holds all startup and shutdown logic so it can return errors instead of exiting.
func run(ctx context.Context, logger, libLogger *slog.Logger, configPath, envPath string) error {
	// stopBot ends the bot from inside; its cause is what run returns.
	ctx, stopBot := context.WithCancelCause(ctx)
	defer stopBot(nil)
	build := version.Read()
	logger.Info("starting", "version", build.Name(), "commit", build.Commit, "modified", build.Modified, "go", build.Go)
	cfg, err := loadConfig(configPath, envPath)
	if err != nil {
		return err
	}
	logger.Info("config loaded", "owners", len(cfg.OwnerIDs), "max_queue_length", cfg.MaxQueueLength,
		"max_voice_sessions", cfg.MaxVoiceSessions, "voice_idle_timeout", cfg.VoiceIdleTimeout,
		"max_concurrent_searches", cfg.MaxConcurrentSearches, "llm_provider", cfg.LLMProvider,
		"llm_user_cooldown", cfg.LLMUserCooldown, "llm_max_concurrent", cfg.LLMMaxConcurrent,
		"llm_history_messages", cfg.LLMHistoryMessages, "llm_history_max_age", cfg.LLMHistoryMaxAge,
		"llm_timeout", cfg.LLMTimeout, "llm_max_prompt_chars", cfg.LLMMaxPromptChars,
		"llm_daily_limit", cfg.LLMDailyLimit, "llm_daily_limit_owners", cfg.LLMDailyLimitOwners,
		"llm_daily_reset_timezone", cfg.LLMDailyResetLocation, "llm_weights", fmt.Sprintf("search=%d image=%d", cfg.LLMWeightSearch, cfg.LLMWeightImage),
		"discord_message_content", cfg.DiscordMessageContent,
		"llm_model", cfg.LLMModel, "llm_max_tokens", cfg.LLMMaxTokens, "llm_reasoning_effort", cfg.LLMReasoningEffort,
		"llm_reminder_model", cfg.LLMReminderModel, "llm_reminder_reasoning_effort", cfg.LLMReminderReasoningEffort,
		"llm_web_search", cfg.LLMWebSearch, "llm_web_search_images", cfg.LLMWebSearchImages, "llm_max_tool_turns", cfg.LLMMaxToolTurns, "disgo", disgo.Version)
	logger.Debug("debug logging enabled")

	// One SQLite database holds the access lists and the audio cache index.
	db, err := store.Open(cfg.Database)
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := os.Stat(filepath.Join(filepath.Dir(cfg.Database), "access.json")); err == nil {
		logger.Warn("data/access.json is no longer used (access lists now live in the database); re-add servers and grants with allow, then delete the file")
	}

	inherit := map[string]string{}
	for _, name := range commands.PlaybackCommands {
		inherit[name] = "play" // test, queue, skip, stop: whoever may play may use them
	}
	inherit[commands.ForgetCommand] = commands.AskCommand // whoever may ask may make it forget
	policy := access.NewPolicy(db.Access(), access.Options{
		Owners:     cfg.OwnerIDs,
		AlwaysOpen: []string{"ping"},
		OwnerOnly:  commands.ManagementCommands,
		Inherit:    inherit,
		Logger:     logger,
	})
	if snap, err := policy.Snapshot(ctx); err == nil {
		logger.Info("database opened", "file", cfg.Database, "guilds", len(snap.Guilds), "grants", len(snap.Grants), "open", len(snap.Open))
	}

	// Downloads: yt-dlp (plus ffmpeg, which yt-dlp calls) into the audio cache.
	ytRecent := &ytdlp.Recent{} // the last download and search, for "debug ytdlp"
	downloader := ytdlp.Downloader{
		Recent:         ytRecent,
		Runner:         ytdlp.ExecRunner{},
		Path:           findTool(logger, "yt-dlp", cfg.YtdlpPath),
		FFmpegLocation: findTool(logger, "ffmpeg", cfg.FFmpegPath),
		JSRuntime:      cfg.YtdlpJSRuntime,
		Cookies:        cfg.YtdlpCookies,
		MaxDuration:    time.Duration(cfg.MaxDurationSeconds) * time.Second,
		Logger:         logger,
	}
	// yt-dlp's version, for "debug" and the log. Asked once now in the
	// background (it takes seconds on a slow CPU), then kept for a while.
	ytVersion := &ytdlp.VersionCache{Ask: downloader.Version}
	go func() {
		if v, err := ytVersion.Version(ctx); err != nil {
			if ctx.Err() == nil { // not just a quick shutdown
				logger.Warn("ytdlp: couldn't ask for its version", "err", err)
			}
		} else {
			logger.Info("ytdlp: version", "version", v)
		}
	}()
	searcher := &ytdlp.Searcher{
		Recent:        ytRecent,
		MaxConcurrent: cfg.MaxConcurrentSearches,
		Logger:        logger,
		Runner:        downloader.Runner,
		Path:          downloader.Path,
		JSRuntime:     downloader.JSRuntime,
		Cookies:       downloader.Cookies,
	}
	if downloader.JSRuntime == "" {
		logger.Warn("ytdlp_js_runtime is not set; YouTube downloads may fail or miss formats")
	}
	if cfg.YtdlpCookies != "" {
		checkCookies(logger, cfg.YtdlpCookies)
		// Each yt-dlp run uses a private copy of the cookies file; this lock
		// guards the real file while it's copied or replaced.
		cookiesLock := &sync.Mutex{}
		downloader.Lock, searcher.Lock = cookiesLock, cookiesLock
		if err := ytdlp.RemoveStaleCookieCopies(cfg.YtdlpCookies); err != nil {
			logger.Warn("couldn't remove leftover cookie copies", "err", err)
		}
	}
	// The queue is created later (it needs the Discord client); until then nothing is queued.
	var q *queue.Manager
	audio, err := audiocache.New(ctx, cfg.CacheDir, audiocache.Options{
		Fetcher:      downloader,
		Index:        db.CacheIndex(),
		Validate:     voice.ValidateFile,
		MaxDownloads: cfg.MaxConcurrentJobs,
		MaxBytes:     cfg.CacheMaxBytes,
		MaxAge:       cfg.CacheMaxAge,
		MinInterval:  cfg.YtdlpMinInterval,
		InUse: func() map[string]bool {
			if q == nil {
				return nil
			}
			return q.InUse()
		},
		Logger: logger,
	})
	if err != nil {
		return err
	}
	if size, err := audio.Size(ctx); err == nil {
		logger.Info("audio cache", "dir", cfg.CacheDir, "bytes", size, "max_bytes", cfg.CacheMaxBytes,
			"max_age", cfg.CacheMaxAge, "download_interval", cfg.YtdlpMinInterval)
	}
	youtube := func(id string) queue.LoadFunc {
		return func(ctx context.Context) (queue.Loaded, error) {
			e, _, err := audio.Get(ctx, id)
			return queue.Loaded{Path: e.Path, Title: e.Title, Duration: e.Duration, OnStart: func() { audio.MarkPlayed(id) }}, err
		}
	}
	// Attached files and direct links to files: downloaded, converted by
	// ffmpeg, and kept only while queued or playing.
	files, err := mediafile.New(mediafile.Options{
		Dir:         filepath.Join(cfg.CacheDir, "files"),
		FFmpeg:      downloader.FFmpegLocation,
		Runner:      ytdlp.ExecRunner{},
		MaxBytes:    cfg.MaxFileBytes,
		MaxDuration: time.Duration(cfg.MaxDurationSeconds) * time.Second,
		// A skipped or stopped file stops downloading or converting at once.
		Active: func(key string) bool { return q == nil || q.InUse()[key] },
		Logger: logger,
	})
	if err != nil {
		return err
	}
	file := func(key string, src mediafile.Source) queue.LoadFunc {
		return func(ctx context.Context) (queue.Loaded, error) {
			r, err := files.Fetch(ctx, key, src)
			return queue.Loaded{Path: r.Path, Title: r.Title, Duration: r.Duration}, err
		}
	}
	tonePath := cfg.TestTone
	tone := func(context.Context) (queue.Loaded, error) {
		if _, err := os.Stat(tonePath); err != nil {
			return queue.Loaded{}, fmt.Errorf("test tone (set test_tone in config.yaml): %w", err)
		}
		return queue.Loaded{Path: tonePath, Title: "Test tone"}, nil
	}

	// Voice: dave-go provides DAVE end-to-end encryption, which Discord requires.
	dave := &discordio.DAVE{}
	client, err := disgo.New(cfg.Token,
		bot.WithLogger(libLogger),
		bot.WithGatewayConfigOpts(gateway.WithIntents(intents(cfg)...),
			// When disgo gives up reconnecting, stop rather than run disconnected.
			gateway.WithCloseHandler(discordio.CloseHandler(ctx, stopBot))),
		// Voice states only: play needs the caller's current channel.
		bot.WithCacheConfigOpts(cache.WithCaches(cache.FlagVoiceStates)),
		bot.WithVoiceManagerConfigOpts(disgovoice.WithDaveSessionCreateFunc(dave.CreateFunc())),
		bot.WithEventManagerConfigOpts(bot.WithAsyncEventsEnabled()),
	)
	if err != nil {
		return fmt.Errorf("create discord client: %w", err)
	}
	logger.Info("voice: DAVE enabled via dave-go")

	// Playback is bound to ctx: on shutdown it stops and leaves voice.
	q = queue.New(ctx, queue.Options{
		Connector:   discordio.VoiceConnector{Manager: client.VoiceManager, DAVE: dave},
		Notifier:    discordio.ChannelNotifier{Sender: client.Rest, Logger: logger},
		Logger:      logger,
		MaxLength:   cfg.MaxQueueLength,
		MaxSessions: cfg.MaxVoiceSessions,
		IdleTimeout: cfg.VoiceIdleTimeout,
	})
	voiceStates := discordio.VoiceStates{Caches: client.Caches}
	go files.SweepLoop(ctx, q.InUse, 0) // a file is deleted once its track is no longer queued or playing

	recent := commands.NewRecentSearches(0, nil) // per-user results for "play <number>"

	// Reminders: saved in the database, fired by the scheduler (started once
	// the gateway is open, so sends work).
	// Before each send it checks that its owner can still see the channel
	// (kicked, lost the channel, or it's deleted: deleted unsent, owners too).
	firer := &commands.RemindFirer{Allowed: policy.Allowed, Reachable: discordio.Reachable(client.Rest),
		Send: discordio.SendTo(client.Rest), Gone: discordio.ChannelGone, Logger: logger}
	scheduler := &remind.Scheduler{Store: db, Fire: firer.Fire, Logger: logger}

	// Allow validates command names against the registry it is part of.
	var registry *commands.Registry
	known := func(name string) bool { _, ok := registry.Lookup(name); return ok }
	cmds := []commands.Command{
		commands.Ping{},
		commands.Play{
			Voice: voiceStates, Queue: q, YouTube: youtube,
			Search: searcher.SearchN, Results: cfg.SearchResults, Recent: recent,
			Spotify: (&spotify.Client{}).Track, SearchMusic: searcher.SearchMusic, Logger: logger,
			File: file, MaxFileBytes: cfg.MaxFileBytes,
		},
		commands.Test{Voice: voiceStates, Queue: q, Tone: tone},
		commands.QueueList{Queue: q},
		commands.Skip{Queue: q},
		commands.Stop{Queue: q},
		commands.Allow{Access: policy, Known: known},
		// Taking away remindme (from a person, a server or everyone) deletes the
		// reminders that lost their access with it.
		commands.Deny{Access: policy, Reminders: db},
		commands.RemindMe{Store: db, Location: cfg.ReminderLocation, Wake: scheduler.Wake, Logger: logger},
	}
	// Owner-only status ("debug …"), mentions only: not a slash command.
	debug := commands.Debug{
		Access: policy, Queue: q.Status, Cache: audio.Status, Search: searcher.Status, Recent: ytRecent,
		Started: time.Now(), Version: build.String(), YtdlpVersion: ytVersion.Version,
		Reminders: db, RemindStats: scheduler.Stats, FireStats: firer.Stats, RemindZone: cfg.ReminderLocation,
	}
	// The LLM bridge: "ask", also reached by mentions that start with no command
	// word. Off (not registered) unless llm_provider is set.
	// remindme has its own grant too: it pings people.
	grantable := []string{commands.DefaultGrantCommand, commands.RemindCommand} // the rest share a grant, are public, or owner-only
	askOn := cfg.LLMProvider != ""
	// The channel's recent ask conversation (RAM only; see ChannelMemory).
	memory := &commands.ChannelMemory{MaxMessages: cfg.LLMHistoryMessages, MaxAge: cfg.LLMHistoryMaxAge}
	answers := &commands.AnswerLog{} // a reply to one of these continues the conversation
	if askOn {
		settings := llm.Settings{
			Provider: cfg.LLMProvider, BaseURL: cfg.LLMBaseURL, Model: cfg.LLMModel, APIKey: cfg.LLMAPIKey,
			Instructions: cfg.LLMSystemPrompt, MaxOutputTokens: cfg.LLMMaxTokens, ReasoningEffort: cfg.LLMReasoningEffort,
			WebSearch: cfg.LLMWebSearch != "off", ImageUnderstanding: cfg.LLMWebSearchImages, MaxTurns: cfg.LLMMaxToolTurns,
			Logger: logger,
		}
		provider, err := llm.New(settings)
		if err != nil {
			return err
		}
		var remindProvider llm.Provider // nil: reminders use provider
		if rs, ok := reminderSettings(cfg, settings); ok {
			if remindProvider, err = llm.New(rs); err != nil {
				return err
			}
			logger.Info("reminders worded by their own model", "model", rs.Model, "reasoning_effort", rs.ReasoningEffort)
		} else if cfg.LLMProvider == "echo" && (cfg.LLMReminderModel != "" || cfg.LLMReminderReasoningEffort != "") {
			logger.Info("llm_reminder_model and llm_reminder_reasoning_effort are ignored with the echo stand-in")
		}
		askCmd := &commands.Ask{
			LLM: provider, RemindLLM: remindProvider, Logger: logger,
			Cooldown: cfg.LLMUserCooldown, MaxConcurrent: cfg.LLMMaxConcurrent, IsOwner: policy.IsOwner,
			MaxPromptChars: cfg.LLMMaxPromptChars, Timeout: cfg.LLMTimeout, Search: cfg.LLMWebSearch,
			Daily: &commands.DailyLimit{
				Limit: cfg.LLMDailyLimit, LimitOwners: cfg.LLMDailyLimitOwners, IsOwner: policy.IsOwner,
				Location: cfg.LLMDailyResetLocation, Store: db,
				WeightSearch: cfg.LLMWeightSearch, WeightImage: cfg.LLMWeightImage,
			},
			Memory: memory, Answers: answers,
		}
		cmds = append(cmds, askCmd, commands.Forget{Memory: memory})
		debug.LLM, debug.RemindLLM, debug.Ask = provider, remindProvider, askCmd
		firer.Ask = askCmd // reminders for people with ask (and allowance left) are worded by the model
		// ask's own limit, plus time to send the reply (or the "couldn't answer" error).
		discordio.HandleTimeout = max(discordio.HandleTimeout, cfg.LLMTimeout+15*time.Second)
		grantable = append(grantable, commands.AskCommand) // its own grant: it may cost money
	}
	cmds = append(cmds, debug)
	registry, err = commands.NewRegistry(cmds...)
	if err != nil {
		return err
	}

	r := router.New(client.ID, registry, policy, logger)
	r.Fallback = commands.AskCommand
	r.IsAnswer = answers.Has
	client.AddEventListeners(
		bot.NewListenerFunc(discordio.GuildMessageHandler(ctx, r, client.Rest, &discordio.ChannelTyping{Sender: client.Rest, Logger: logger})),
		// Slash commands: same router, same access policy as mentions.
		bot.NewListenerFunc(discordio.SlashCommandHandler(ctx, r, client.Rest, cfg.UnauthorizedMessage, logger)),
		// Removed from voice by someone else: discard that server's queue.
		// A question deleted in Discord is dropped from ask's memory too.
		bot.NewListenerFunc(discordio.MessageDeleteHandler(memory.ForgetMessage)),
		bot.NewListenerFunc(discordio.BotVoiceLeaveHandler(client.ID, func(guildID snowflake.ID) { q.Disconnected(guildID) })),
		// A reconnect loop logs in again each time; stop well before Discord
		// resets the token (about 1,000 logins a day).
		bot.NewListenerFunc(discordio.ReadyHandler(&discordio.LoginGuard{Max: 10, Window: time.Hour, Now: time.Now}, stopBot)),
	)

	// Replace the registered slash commands with this build's list, so Discord
	// always matches the code. If it fails, mentions still work.
	if registered, err := client.Rest.SetGlobalCommands(client.ApplicationID, discordio.SlashCommands(grantable, askOn, askOn && cfg.LLMWebSearch == commands.SearchOnRequest)); err != nil {
		logger.Warn("couldn't register slash commands; @mentions still work", "err", err)
	} else {
		logger.Info("slash commands registered", "count", len(registered))
	}

	if err := client.OpenGateway(ctx); err != nil {
		if s, ok := discordio.PermanentClose(err); ok {
			return s
		}
		return fmt.Errorf("connect to discord gateway: %w", err)
	}
	reminding := make(chan struct{})
	go func() { scheduler.Run(ctx); close(reminding) }()
	logger.Info("running; press Ctrl+C to stop")

	<-ctx.Done()
	logger.Info("shutting down")
	q.Wait()     // ctx is cancelled, so playback stops, voice is left, and downloads end
	audio.Wait() // and the cache's purge loop stops
	<-reminding  // a reminder being sent is left for after the restart
	closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client.Close(closeCtx)
	if cause := context.Cause(ctx); !errors.Is(cause, context.Canceled) {
		return cause // stopped from inside, not by a signal
	}
	return nil
}

// reminderSettings are the model settings for wording reminders, when
// llm_reminder_model or llm_reminder_reasoning_effort sets them apart from
// ask's (ok false: reminders use ask's provider). Wording a reminder never
// searches or looks at images. The echo stand-in has no models to choose.
func reminderSettings(cfg config.Config, ask llm.Settings) (llm.Settings, bool) {
	if cfg.LLMProvider == "echo" || (cfg.LLMReminderModel == "" && cfg.LLMReminderReasoningEffort == "") {
		return llm.Settings{}, false
	}
	s := ask
	if cfg.LLMReminderModel != "" {
		s.Model = cfg.LLMReminderModel
	}
	s.ReasoningEffort = cfg.LLMReminderReasoningEffort
	s.WebSearch, s.ImageUnderstanding = false, false
	return s, true
}

// findTool returns the configured path for a tool, or finds it on PATH
// (exec.LookPath handles .exe on Windows). A missing tool is logged, not
// fatal: ping and access management still work, and downloads report it.
func findTool(logger *slog.Logger, name, configured string) string {
	if configured != "" {
		return configured
	}
	path, err := exec.LookPath(name)
	if err != nil {
		logger.Error("tool not found on PATH; set its path in config.yaml", "tool", name)
		return name
	}
	logger.Info("tool found", "tool", name, "path", path)
	return path
}

// checkCookies warns early if yt-dlp's cookies file is missing or read-only
// (yt-dlp writes refreshed cookies back to it). Only the path is ever logged:
// the file is a login credential.
func checkCookies(logger *slog.Logger, path string) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		logger.Error("ytdlp_cookies is set but the file is missing or not writable; downloads may be blocked", "path", path, "err", err)
		return
	}
	f.Close()
	logger.Info("yt-dlp cookies in use", "path", path)
}
