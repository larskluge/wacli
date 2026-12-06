package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/openclaw/wacli/internal/app"
	"github.com/openclaw/wacli/internal/config"
	"github.com/openclaw/wacli/internal/delegate"
	"github.com/openclaw/wacli/internal/lock"
	"github.com/openclaw/wacli/internal/out"
	"github.com/openclaw/wacli/internal/wa"
	"github.com/spf13/cobra"
)

const sourceVersion = "0.31.0"

var version string

const releaseLinkerSettingPrefix = "wacli-release-linker-version=["

var releaseLinkerSetting string

func effectiveVersion() string {
	if version == "" && releaseLinkerSetting == "" {
		return sourceVersion
	}
	// Source/HEAD package builds historically set only main.version. Official
	// release artifacts additionally require the marker during verification.
	if version != "" && releaseLinkerSetting == "" {
		return version
	}
	if version != "" && releaseLinkerSetting == releaseLinkerSettingPrefix+version+"]" {
		return version
	}
	return "invalid-release-linker-version"
}

const docsURL = "https://wacli.sh"

type rootFlags struct {
	storeDir   string
	sessionDir string
	socketDir  string
	account    string
	asJSON     bool
	fullOutput bool
	events     bool
	timeout    time.Duration
	readOnly   bool
	lockWait   time.Duration
}

func execute(args []string) error {
	root, flags := newRootCmd()
	help, err := checkArguments(root, args)
	if help != nil {
		return help.Help()
	}
	if err == nil {
		root.SetArgs(args)
		err = root.Execute()
	}
	if err != nil {
		writeRootError(*flags, err)
	}
	return err
}

func newRootCmd() (*cobra.Command, *rootFlags) {
	var flags rootFlags

	rootCmd := &cobra.Command{
		Use:           "wacli",
		Short:         "WhatsApp CLI: sync, search, send",
		Long:          "wacli is a WhatsApp CLI for syncing, searching, and sending from local scripts.\n\nDocs: " + docsURL,
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       effectiveVersion(),
		PersistentPreRun: func(cmd *cobra.Command, args []string) {
			if cmd.Name() == "help" || cmd.DisableFlagParsing {
				return
			}
			applyDeviceLabel()
			wa.SetLibsignalEvents(out.NewEventWriter(os.Stderr, flags.events))
		},
	}
	rootCmd.SetVersionTemplate("wacli {{.Version}}\n")

	rootCmd.PersistentFlags().StringVar(&flags.storeDir, "store", "", "store directory (default: $WACLI_STORE_DIR, XDG state dir on Linux, or ~/.wacli)")
	rootCmd.PersistentFlags().StringVar(&flags.sessionDir, "session-dir", "", "directory of session.db, the WhatsApp device session (default: $WACLI_SESSION_DIR, or the store directory)")
	rootCmd.PersistentFlags().StringVar(&flags.socketDir, "socket-dir", "", "directory of .send.sock, the follow process's delegate socket (default: $WACLI_SOCKET_DIR, or the store directory)")
	rootCmd.PersistentFlags().StringVar(&flags.account, "account", "", "named account from config.yaml")
	rootCmd.PersistentFlags().BoolVar(&flags.asJSON, "json", false, "output JSON instead of human-readable text")
	rootCmd.PersistentFlags().BoolVar(&flags.fullOutput, "full", false, "disable truncation in table output")
	rootCmd.PersistentFlags().BoolVar(&flags.events, "events", false, "emit machine-readable NDJSON lifecycle events on stderr")
	rootCmd.PersistentFlags().DurationVar(&flags.timeout, "timeout", 5*time.Minute, "command timeout (non-sync commands)")
	rootCmd.PersistentFlags().DurationVar(&flags.lockWait, "lock-wait", 0, "wait for the store lock before failing (write commands); a running sync --follow takes supported commands at once")
	rootCmd.PersistentFlags().BoolVar(&flags.readOnly, "read-only", false, "reject commands that intentionally write WhatsApp or the local store (or set WACLI_READONLY=1)")

	rootCmd.AddCommand(newVersionCmd())
	rootCmd.AddCommand(newAccountsCmd(&flags))
	rootCmd.AddCommand(newDoctorCmd(&flags))
	rootCmd.AddCommand(newAuthCmd(&flags))
	rootCmd.AddCommand(newSyncCmd(&flags))
	rootCmd.AddCommand(newMessagesCmd(&flags))
	rootCmd.AddCommand(newCallsCmd(&flags))
	rootCmd.AddCommand(newSendCmd(&flags))
	rootCmd.AddCommand(newPollCmd(&flags))
	rootCmd.AddCommand(newPollsCmd(&flags))
	rootCmd.AddCommand(newMediaCmd(&flags))
	rootCmd.AddCommand(newContactsCmd(&flags))
	rootCmd.AddCommand(newChatsCmd(&flags))
	rootCmd.AddCommand(newLabelsCmd(&flags))
	rootCmd.AddCommand(newGroupsCmd(&flags))
	rootCmd.AddCommand(newChannelsCmd(&flags))
	rootCmd.AddCommand(newHistoryCmd(&flags))
	rootCmd.AddCommand(newPresenceCmd(&flags))
	rootCmd.AddCommand(newProfileCmd(&flags))
	rootCmd.AddCommand(newDocsCmd(&flags))
	rootCmd.AddCommand(newStoreCmd(&flags))

	rootCmd.InitDefaultHelpCmd()
	rootCmd.InitDefaultCompletionCmd()
	return rootCmd, &flags
}

func writeRootError(flags rootFlags, err error) {
	if err == nil {
		return
	}
	if flags.events {
		_ = out.NewEventWriter(os.Stderr, true).Emit("error", map[string]any{"message": err.Error()})
		return
	}
	_ = out.WriteError(os.Stderr, flags.asJSON, err)
}

func newApp(ctx context.Context, flags *rootFlags, needLock bool, allowUnauthed bool) (*app.App, *lock.Lock, error) {
	dirs, err := resolveAppDirs(flags)
	if err != nil {
		return nil, nil, err
	}

	var lk *lock.Lock
	if needLock {
		lk, err = lock.AcquireWithTimeout(ctx, dirs.store, flags.lockWait)
		if err != nil {
			return nil, nil, err
		}
	}
	return openStoreApp(flags, dirs, lk, allowUnauthed)
}

// newAppOrDelegate opens a writable app, or lets a running sync --follow do the
// command while it holds the store lock. A nil app means the command is over:
// return the error, which is nil when sync completed the command.
func newAppOrDelegate(ctx context.Context, flags *rootFlags, run func(context.Context, error) error) (*app.App, *lock.Lock, error) {
	dirs, err := resolveAppDirs(flags)
	if err != nil {
		return nil, nil, err
	}
	lk, err := delegate.AcquireOrDelegate(ctx, dirs.store, dirs.socket, flags.lockWait, run)
	if lk == nil {
		return nil, nil, err
	}
	return openStoreApp(flags, dirs, lk, false)
}

func openStoreApp(flags *rootFlags, dirs appDirs, lk *lock.Lock, allowUnauthed bool) (*app.App, *lock.Lock, error) {
	a, err := app.New(app.Options{
		StoreDir:      dirs.store,
		SessionDir:    dirs.session,
		SocketDir:     dirs.socket,
		Version:       effectiveVersion(),
		JSON:          flags.asJSON,
		Events:        out.NewEventWriter(os.Stderr, flags.events),
		AllowUnauthed: allowUnauthed,
		ReadOnly:      flags.isReadOnly(),
	})
	if err != nil {
		if lk != nil {
			_ = lk.Release()
		}
		return nil, nil, err
	}

	return a, lk, nil
}

func openLiveApp(ctx context.Context, flags *rootFlags) (*app.App, *lock.Lock, error) {
	a, lk, err := newApp(ctx, flags, true, false)
	if err != nil {
		return nil, nil, err
	}
	if err := connectAuthenticated(ctx, a); err != nil {
		closeApp(a, lk)
		return nil, nil, err
	}
	return a, lk, nil
}

// Commands that delegate on lock contention must handle newApp errors before connecting.
func connectAuthenticated(ctx context.Context, a *app.App) error {
	if err := a.EnsureAuthed(ctx); err != nil {
		return err
	}
	return a.Connect(ctx, false, nil)
}

// appDirs are the directories an app uses. The session and the delegate socket
// are in the store directory unless a flag or its variable names another.
type appDirs struct{ store, session, socket string }

func resolveAppDirs(flags *rootFlags) (appDirs, error) {
	store, err := resolveStoreDir(flags)
	if err != nil {
		return appDirs{}, err
	}
	session, err := resolveSessionDir(flags, store)
	if err != nil {
		return appDirs{}, err
	}
	socket, err := resolveSocketDir(flags, store)
	if err != nil {
		return appDirs{}, err
	}
	return appDirs{store: store, session: session, socket: socket}, nil
}

func resolveStoreDir(flags *rootFlags) (string, error) {
	storeDir := ""
	account := ""
	if flags != nil {
		storeDir = flags.storeDir
		account = strings.TrimSpace(flags.account)
	}
	if storeDir != "" && account != "" {
		return "", fmt.Errorf("--store and --account cannot be combined")
	}
	switch {
	case storeDir != "":
	case account != "":
		resolved, _, err := config.ResolveAccountStore(config.DefaultConfigPath(), account)
		if err != nil {
			return "", err
		}
		storeDir = resolved
	case os.Getenv(config.EnvStoreDir) != "":
		storeDir = config.DefaultStoreDir()
	default:
		path := config.DefaultConfigPath()
		cfg, _, err := config.LoadAccountsConfigIfExists(path)
		if err != nil {
			return "", err
		}
		if account, ok := cfg.Account(path, cfg.DefaultAccount); ok {
			storeDir = account.StoreDir
		} else {
			storeDir = config.DefaultStoreDir()
		}
	}
	storeDir, _ = filepath.Abs(storeDir)
	return storeDir, nil
}

// resolveSessionDir returns the directory of session.db: --session-dir, else
// $WACLI_SESSION_DIR, else the store directory. A named account keeps its
// session in its own store, so neither override combines with --account.
func resolveSessionDir(flags *rootFlags, storeDir string) (string, error) {
	sessionDir := ""
	account := ""
	if flags != nil {
		sessionDir = flags.sessionDir
		account = strings.TrimSpace(flags.account)
	}
	if sessionDir == "" {
		sessionDir = os.Getenv(config.EnvSessionDir)
	}
	if sessionDir == "" {
		return storeDir, nil
	}
	if account != "" {
		return "", fmt.Errorf("--session-dir (or $%s) and --account cannot be combined", config.EnvSessionDir)
	}
	return filepath.Abs(sessionDir)
}

// resolveSocketDir returns the directory of .send.sock, the follow process's
// delegate socket: --socket-dir, else $WACLI_SOCKET_DIR, else the store
// directory. The follow process listens there and every other invocation dials
// there, so both must be given the same directory. A named account keeps its
// socket in its own store, so neither override combines with --account.
func resolveSocketDir(flags *rootFlags, storeDir string) (string, error) {
	socketDir := ""
	account := ""
	if flags != nil {
		socketDir = flags.socketDir
		account = strings.TrimSpace(flags.account)
	}
	if socketDir == "" {
		socketDir = os.Getenv(config.EnvSocketDir)
	}
	if socketDir == "" {
		return storeDir, nil
	}
	if account != "" {
		return "", fmt.Errorf("--socket-dir (or $%s) and --account cannot be combined", config.EnvSocketDir)
	}
	return filepath.Abs(socketDir)
}

func (f *rootFlags) isReadOnly() bool {
	if f == nil {
		return false
	}
	if f.readOnly {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("WACLI_READONLY"))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func (f *rootFlags) requireWritable() error {
	if f.isReadOnly() {
		return fmt.Errorf("read-only mode: command would intentionally modify WhatsApp or the local store")
	}
	return nil
}

func withTimeout(ctx context.Context, flags *rootFlags) (context.Context, context.CancelFunc) {
	if flags.timeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, flags.timeout)
}

func closeApp(a *app.App, lk *lock.Lock) {
	if a != nil {
		a.Close()
	}
	if lk != nil {
		_ = lk.Release()
	}
}
