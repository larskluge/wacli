package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openclaw/wacli/internal/config"
	"github.com/openclaw/wacli/internal/lock"
)

func captureRootStderr(t *testing.T, fn func()) string {
	t.Helper()
	return captureRootOutput(t, &os.Stderr, fn)
}

func captureRootStdout(t *testing.T, fn func()) string {
	t.Helper()
	return captureRootOutput(t, &os.Stdout, fn)
}

func captureRootOutput(t *testing.T, stream **os.File, fn func()) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "output")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	orig := *stream
	*stream = f
	defer func() { *stream = orig }()
	fn()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	output, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return string(output)
}

func TestWriteRootErrorEventsUsesNDJSON(t *testing.T) {
	raw := captureRootStderr(t, func() {
		writeRootError(rootFlags{events: true}, errors.New("boom"))
	})

	var evt struct {
		Event string         `json:"event"`
		Data  map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &evt); err != nil {
		t.Fatalf("root error was not NDJSON: %q: %v", raw, err)
	}
	if evt.Event != "error" {
		t.Fatalf("event = %q, want error", evt.Event)
	}
	if evt.Data["message"] != "boom" {
		t.Fatalf("message = %#v, want boom", evt.Data["message"])
	}
}

func TestRootFlagsReadOnlyFlag(t *testing.T) {
	flags := &rootFlags{readOnly: true}

	if !flags.isReadOnly() {
		t.Fatal("isReadOnly = false, want true")
	}
	err := flags.requireWritable()
	if err == nil || !strings.Contains(err.Error(), "read-only mode") {
		t.Fatalf("requireWritable error = %v", err)
	}
}

func TestRootFlagsReadOnlyEnv(t *testing.T) {
	t.Setenv("WACLI_READONLY", "yes")

	if !(&rootFlags{}).isReadOnly() {
		t.Fatal("isReadOnly = false, want true")
	}
}

func TestResolveStoreDirAccount(t *testing.T) {
	isolateAccountConfigHome(t)
	cfgPath := config.DefaultConfigPath()
	cfg := &config.AccountsConfig{
		Accounts: map[string]config.AccountEntry{
			"work": {Store: "accounts/work"},
		},
	}
	if err := config.SaveAccountsConfig(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}

	got, err := resolveStoreDir(&rootFlags{account: "work"})
	if err != nil {
		t.Fatalf("resolveStoreDir: %v", err)
	}
	want := filepath.Join(filepath.Dir(cfgPath), "accounts", "work")
	if got != want {
		t.Fatalf("storeDir = %q, want %q", got, want)
	}
}

func TestResolveStoreDirStoreAndAccountConflict(t *testing.T) {
	_, err := resolveStoreDir(&rootFlags{storeDir: "/tmp/wacli", account: "work"})
	if err == nil || !strings.Contains(err.Error(), "cannot be combined") {
		t.Fatalf("resolveStoreDir error = %v, want conflict", err)
	}
}

func TestResolveStoreDirEnvBeatsDefaultAccount(t *testing.T) {
	isolateAccountConfigHome(t)
	cfgPath := config.DefaultConfigPath()
	cfg := &config.AccountsConfig{
		DefaultAccount: "work",
		Accounts: map[string]config.AccountEntry{
			"work": {Store: "accounts/work"},
		},
	}
	if err := config.SaveAccountsConfig(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	envStore := filepath.Join(t.TempDir(), "env-store")
	t.Setenv(config.EnvStoreDir, envStore)

	got, err := resolveStoreDir(&rootFlags{})
	if err != nil {
		t.Fatalf("resolveStoreDir: %v", err)
	}
	if got != envStore {
		t.Fatalf("storeDir = %q, want %q", got, envStore)
	}
}

func isolateAccountConfigHome(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	t.Setenv(config.EnvStoreDir, "")
	t.Setenv(config.EnvConfig, "")
}

func TestOpenLiveAppReleasesLockWhenUnauthenticated(t *testing.T) {
	t.Setenv("WACLI_READONLY", "")
	flags := &rootFlags{storeDir: t.TempDir()}
	a, lk, err := openLiveApp(t.Context(), flags)
	if err == nil {
		closeApp(a, lk)
		t.Fatal("empty store opened a live session")
	}
	if !strings.Contains(err.Error(), "not authenticated") {
		t.Fatal(err)
	}
	next, err := lock.Acquire(flags.storeDir)
	if err != nil {
		t.Fatalf("reopen after failed authentication: %v", err)
	}
	if err := next.Release(); err != nil {
		t.Fatal(err)
	}
}

// The commands a running sync can take open the app on a path of their own.
func TestNewAppOrDelegateUsesSessionDir(t *testing.T) {
	t.Setenv("WACLI_READONLY", "")
	flags := &rootFlags{storeDir: t.TempDir(), sessionDir: t.TempDir()}
	a, lk, err := newAppOrDelegate(t.Context(), flags, func(context.Context, error) error {
		t.Error("delegated with the store lock free")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer closeApp(a, lk)
	if got, want := a.SessionPath(), filepath.Join(flags.sessionDir, "session.db"); got != want {
		t.Fatalf("SessionPath = %q, want %q", got, want)
	}
}

func TestResolveSessionDirDefaultsToStoreDir(t *testing.T) {
	t.Setenv(config.EnvSessionDir, "")
	storeDir := t.TempDir()
	got, err := resolveSessionDir(&rootFlags{}, storeDir)
	if err != nil {
		t.Fatalf("resolveSessionDir: %v", err)
	}
	if got != storeDir {
		t.Fatalf("sessionDir = %q, want the store dir %q", got, storeDir)
	}
}

func TestResolveSessionDirEnv(t *testing.T) {
	envDir := filepath.Join(t.TempDir(), "env-session")
	t.Setenv(config.EnvSessionDir, envDir)
	got, err := resolveSessionDir(&rootFlags{}, t.TempDir())
	if err != nil {
		t.Fatalf("resolveSessionDir: %v", err)
	}
	if got != envDir {
		t.Fatalf("sessionDir = %q, want %q", got, envDir)
	}
}

func TestResolveSessionDirFlagBeatsEnv(t *testing.T) {
	t.Setenv(config.EnvSessionDir, filepath.Join(t.TempDir(), "env-session"))
	flagDir := filepath.Join(t.TempDir(), "flag-session")
	got, err := resolveSessionDir(&rootFlags{sessionDir: flagDir}, t.TempDir())
	if err != nil {
		t.Fatalf("resolveSessionDir: %v", err)
	}
	if got != flagDir {
		t.Fatalf("sessionDir = %q, want %q", got, flagDir)
	}
}

func TestResolveSessionDirAccountConflict(t *testing.T) {
	t.Setenv(config.EnvSessionDir, "")
	_, err := resolveSessionDir(&rootFlags{sessionDir: "/tmp/wacli-session", account: "work"}, "/tmp/wacli")
	if err == nil || !strings.Contains(err.Error(), "cannot be combined") {
		t.Fatalf("resolveSessionDir error = %v, want conflict", err)
	}
	t.Setenv(config.EnvSessionDir, "/tmp/wacli-session")
	_, err = resolveSessionDir(&rootFlags{account: "work"}, "/tmp/wacli")
	if err == nil || !strings.Contains(err.Error(), "cannot be combined") {
		t.Fatalf("resolveSessionDir env error = %v, want conflict", err)
	}
}

func TestResolveSocketDirDefaultsToStoreDir(t *testing.T) {
	t.Setenv(config.EnvSocketDir, "")
	storeDir := t.TempDir()
	got, err := resolveSocketDir(&rootFlags{}, storeDir)
	if err != nil {
		t.Fatalf("resolveSocketDir: %v", err)
	}
	if got != storeDir {
		t.Fatalf("socketDir = %q, want the store dir %q", got, storeDir)
	}
}

func TestResolveSocketDirEnv(t *testing.T) {
	envDir := filepath.Join(t.TempDir(), "env-socket")
	t.Setenv(config.EnvSocketDir, envDir)
	got, err := resolveSocketDir(&rootFlags{}, t.TempDir())
	if err != nil {
		t.Fatalf("resolveSocketDir: %v", err)
	}
	if got != envDir {
		t.Fatalf("socketDir = %q, want %q", got, envDir)
	}
}

func TestResolveSocketDirFlagBeatsEnv(t *testing.T) {
	t.Setenv(config.EnvSocketDir, filepath.Join(t.TempDir(), "env-socket"))
	flagDir := filepath.Join(t.TempDir(), "flag-socket")
	got, err := resolveSocketDir(&rootFlags{socketDir: flagDir}, t.TempDir())
	if err != nil {
		t.Fatalf("resolveSocketDir: %v", err)
	}
	if got != flagDir {
		t.Fatalf("socketDir = %q, want %q", got, flagDir)
	}
}

func TestResolveSocketDirAccountConflict(t *testing.T) {
	t.Setenv(config.EnvSocketDir, "")
	_, err := resolveSocketDir(&rootFlags{socketDir: "/tmp/wacli-ipc", account: "work"}, "/tmp/wacli")
	if err == nil || !strings.Contains(err.Error(), "cannot be combined") {
		t.Fatalf("resolveSocketDir error = %v, want conflict", err)
	}
	t.Setenv(config.EnvSocketDir, "/tmp/wacli-ipc")
	_, err = resolveSocketDir(&rootFlags{account: "work"}, "/tmp/wacli")
	if err == nil || !strings.Contains(err.Error(), "cannot be combined") {
		t.Fatalf("resolveSocketDir env error = %v, want conflict", err)
	}
}
